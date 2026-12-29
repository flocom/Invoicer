package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/flocom/invoicer/internal/i18n"
	"github.com/flocom/invoicer/internal/money"
	"github.com/flocom/invoicer/internal/paypal"
	"github.com/flocom/invoicer/internal/store"
	"github.com/flocom/invoicer/internal/stripe"
)

// Payment methods saved by PayPal: the PayPal account or the card used to pay
// an invoice is saved like a Stripe card (same setting, same list on the
// client page), then charged without the client.

// CanCharge tells whether the company can charge this saved method now.
func CanCharge(co *store.Company, card *store.SavedCard) bool {
	if card.IsPayPal() {
		return co.HasPayPal()
	}
	return co.HasStripe()
}

// ChargeableCards lists the client's saved methods that can be charged, the
// default one first.
func (a *App) ChargeableCards(co *store.Company, clientID int64) []*store.SavedCard {
	all, err := a.Store.Cards(co.ID, clientID)
	if err != nil {
		return nil
	}
	var out []*store.SavedCard
	for _, c := range all {
		if CanCharge(co, c) {
			out = append(out, c)
		}
	}
	return out
}

// ScheduleCard is the method a recurring invoice is charged on: the client's
// default one, among the ways to pay the schedule offers. Nil without any.
func (a *App) ScheduleCard(co *store.Company, r *store.Recurring) *store.SavedCard {
	for _, c := range a.ChargeableCards(co, r.ClientID) {
		if (c.IsPayPal() && r.PayPalPayment) || (!c.IsPayPal() && r.CardPayment) {
			return c
		}
	}
	return nil
}

// ForgetCard deletes a saved method, at Stripe or PayPal too.
func (a *App) ForgetCard(ctx context.Context, co *store.Company, card *store.SavedCard) error {
	if CanCharge(co, card) {
		var err error
		if card.IsPayPal() {
			err = paypal.DeleteSaved(ctx, a.PayPalCredentials(co), card.PaymentMethod)
		} else {
			err = stripe.DetachCard(ctx, a.StripeKey(co), card.PaymentMethod)
		}
		if err != nil {
			slog.Warn("saved card not removed from the provider", "card", card.ID, "err", err)
		}
	}
	return a.Store.DeleteCard(co.ID, card.ClientID, card.ID)
}

// ---------- saving ----------

// keepPayPalMethod saves the payment method of a paid order when PayPal gave
// its token. final tells the order was read again: without any trace of a
// saved method, PayPal did not save it, and the owner is told.
func (a *App) keepPayPalMethod(ctx context.Context, co *store.Company, inv *store.Invoice, orderID string, m *paypal.SavedMethod, final bool) {
	switch {
	case m == nil && final:
		a.Store.SetPayPalVault(orderID, store.VaultNone)
		a.logStripe(co, inv, store.StripeLog{Event: "paypal.not_saved", Level: "warn", Ref: orderID})
	case m == nil || m.ID == "":
		// being saved: followed up by the webhook and ReconcilePayPal
	default:
		if err := a.savePayPalMethod(ctx, co, inv.ClientID, m); err != nil {
			slog.Warn("cannot save the PayPal payment method", "order", orderID, "err", err)
			return
		}
		a.Store.SetPayPalVault(orderID, store.VaultDone)
	}
}

func (a *App) savePayPalMethod(ctx context.Context, co *store.Company, clientID int64, m *paypal.SavedMethod) error {
	card := &store.SavedCard{CompanyID: co.ID, ClientID: clientID, Provider: store.ProviderPayPal, PaymentMethod: m.ID, Type: "card",
		Brand: m.Brand, Last4: m.Last4, ExpMonth: m.ExpMonth, ExpYear: m.ExpYear}
	if m.Wallet {
		card.Type, card.Email = "paypal", m.Email
	}
	if known, err := a.Store.CardByToken(co.ID, store.ProviderPayPal, m.ID); err == nil && known.ClientID == clientID {
		return nil // told twice (payment and webhook)
	}
	before, _ := a.Store.Cards(co.ID, clientID)
	if err := a.Store.SaveCard(card); err != nil {
		return err
	}
	a.Store.Audit(0, co.ID, "", "card.saved", fmt.Sprintf("client %d: %s", clientID, card.Label()))
	a.logStripe(co, nil, store.StripeLog{ClientID: clientID, Event: "card.saved", Level: "ok", Ref: m.ID, Detail: card.Label()})
	// each payment gives a new token: drop the previous one of the same
	// account or card
	for _, old := range before {
		if old.IsPayPal() && old.Label() == card.Label() {
			if err := a.ForgetCard(ctx, co, old); err != nil {
				slog.Warn("cannot remove the previous token", "card", old.ID, "err", err)
			}
		}
	}
	return nil
}

// handlePayPalToken applies the events about saved payment methods.
func (a *App) handlePayPalToken(ctx context.Context, co *store.Company, ev *paypal.Event) error {
	if ev.EventType == paypal.EventTokenDeleted {
		// removed by the client in their PayPal account (or by us)
		card, err := a.Store.CardByToken(co.ID, store.ProviderPayPal, ev.Resource.ID)
		if err != nil {
			return nil
		}
		a.logStripe(co, nil, store.StripeLog{ClientID: card.ClientID, Event: "card.removed", Level: "warn", Ref: card.PaymentMethod, Detail: card.Label()})
		return a.Store.DeleteCard(co.ID, card.ClientID, card.ID)
	}
	o, err := a.Store.PayPalOrder(ev.OrderID())
	if err != nil || o.CompanyID != co.ID || o.Vault != store.VaultAsked {
		return nil
	}
	inv, err := a.Store.Invoice(co.ID, o.InvoiceID)
	if err != nil {
		return nil
	}
	a.keepPayPalMethod(ctx, co, inv, o.ID, ev.Saved(), false)
	return nil
}

// followPayPalMethods reads again the paid orders whose payment method was
// still being saved.
func (a *App) followPayPalMethods(ctx context.Context) {
	orders, err := a.Store.AwaitedPayPalMethods()
	if err != nil {
		return
	}
	for _, known := range orders {
		co, err := a.Store.Company(known.CompanyID)
		if err != nil || !co.HasPayPal() {
			continue
		}
		inv, err := a.Store.Invoice(co.ID, known.InvoiceID)
		if err != nil {
			continue
		}
		if o, err := paypal.GetOrder(ctx, a.PayPalCredentials(co), known.ID); err == nil {
			a.keepPayPalMethod(ctx, co, inv, known.ID, o.Saved(), true)
		}
	}
}

// syncPayPalEvents subscribes the webhooks made by earlier versions to the
// events about saved payment methods (once per start).
func (a *App) syncPayPalEvents(ctx context.Context) {
	cos, err := a.Store.PayPalCompanies()
	if err != nil {
		return
	}
	for _, co := range cos {
		if co.PayPalWebhookID == "" {
			continue
		}
		if _, done := a.payPalEvents.LoadOrStore(co.PayPalWebhookID, true); done {
			continue
		}
		if err := paypal.UpdateWebhookEvents(ctx, a.PayPalCredentials(co), co.PayPalWebhookID); err != nil {
			slog.Warn("paypal: webhook events not updated", "company", co.ID, "err", err)
		}
	}
}

// ---------- charging ----------

// replayFor is how long an unanswered charge may be asked again: PayPal
// remembers a request id for 6 hours, so within that time it cannot charge
// the client twice.
const replayFor = 5 * time.Hour

// chargePayPal charges the amount due on a method saved by PayPal.
func (a *App) chargePayPal(ctx context.Context, co *store.Company, inv *store.Invoice, card *store.SavedCard, automatic bool, userID int64) (*store.CardCharge, error) {
	if !co.HasPayPal() {
		return nil, errors.New("PayPal is not available")
	}
	defer a.lockInvoice(inv.ID)()
	inv, err := a.Store.Invoice(co.ID, inv.ID)
	if err != nil {
		return nil, err
	}
	if inv.Status != store.StatusOpen || inv.Due() <= 0 {
		return nil, errors.New("this invoice has nothing left to pay")
	}
	if running, err := a.Store.InvoiceCharges(inv.ID); err != nil {
		return nil, err
	} else {
		for _, ch := range running {
			if ch.Status == "processing" {
				return nil, errors.New("a payment of this invoice is already being processed")
			}
		}
	}
	// reach PayPal before anything is charged: a failure here is harmless
	if err := paypal.Verify(ctx, a.PayPalCredentials(co)); err != nil {
		return nil, err
	}
	ch := &store.CardCharge{CompanyID: co.ID, InvoiceID: inv.ID, CardID: card.ID, CardLabel: card.Label(), Amount: inv.Due(),
		Automatic: automatic, CreatedBy: userID, Provider: store.ProviderPayPal}
	if err := a.Store.CreateCharge(ch); err != nil {
		return nil, err
	}
	// "processing" from now on: if the server stops here, ReconcilePayPal
	// finds out what happened
	if err := a.Store.UpdateCharge(ch.ID, "", "processing", ""); err != nil {
		return nil, err
	}
	return ch, a.sendPayPalCharge(ctx, co, inv, card, ch)
}

// sendPayPalCharge asks PayPal for the money of a charge. Asking again for
// the same charge never takes it twice.
func (a *App) sendPayPalCharge(ctx context.Context, co *store.Company, inv *store.Invoice, card *store.SavedCard, ch *store.CardCharge) error {
	creds := a.PayPalCredentials(co)
	p := paypal.ChargeParams{Amount: ch.Amount, Currency: inv.Currency, Description: i18n.T(i18n.Norm(inv.Lang), "pdf.invoice") + " " + inv.Number,
		CustomID: co.PublicID + ":" + strconv.FormatInt(inv.ID, 10), Token: card.PaymentMethod, Wallet: card.IsWallet(), Recurring: inv.RecurringID != 0,
		RequestID: "invoicer-charge-" + co.PublicID + "-" + strconv.FormatInt(ch.ID, 10)}
	o, err := paypal.ChargeSaved(ctx, creds, p)
	if err != nil && !paypal.Refused(err) {
		o, err = paypal.ChargeSaved(ctx, creds, p)
	}
	if err != nil {
		if paypal.Refused(err) {
			return a.payPalChargeFailed(co, inv, ch, err.Error())
		}
		slog.Warn("paypal: charge without answer", "invoice", inv.ID, "charge", ch.ID, "err", err)
		ch.Status = "processing"
		if _, again := a.payPalPending.LoadOrStore(fmt.Sprintf("charge-%d", ch.ID), true); !again {
			a.logStripe(co, inv, store.StripeLog{Event: "charge.processing", Level: "warn", Amount: ch.Amount, Detail: ch.CardLabel + " — " + err.Error()})
		}
		return nil
	}
	if _, err := a.Store.PayPalOrder(o.ID); err != nil {
		if err := a.Store.SavePayPalOrder(store.PayPalOrder{ID: o.ID, CompanyID: co.ID, InvoiceID: inv.ID, Amount: ch.Amount, Currency: inv.Currency}); err != nil {
			return err // asked again by ReconcilePayPal
		}
	}
	ch.PaymentIntent = o.ID
	a.Store.UpdateCharge(ch.ID, o.ID, "processing", "")
	return a.settlePayPalCharge(ctx, co, inv, ch)
}

// settlePayPalCharge records the outcome of the order of a charge.
func (a *App) settlePayPalCharge(ctx context.Context, co *store.Company, inv *store.Invoice, ch *store.CardCharge) error {
	paid, err := a.ApplyPayPalOrder(ctx, co, ch.PaymentIntent)
	if paid {
		ch.Status = "succeeded"
		a.Store.UpdateCharge(ch.ID, ch.PaymentIntent, "succeeded", "")
		a.logStripe(co, inv, store.StripeLog{Event: "charge.succeeded", Level: "ok", Ref: ch.PaymentIntent, Amount: ch.Amount, Detail: ch.CardLabel})
		return nil
	}
	if errors.Is(err, ErrPayPalNotApproved) {
		// PayPal wants the client to confirm: impossible without them
		a.Store.SetPayPalOrderStatus(ch.PaymentIntent, "failed")
		return a.payPalChargeFailed(co, inv, ch, "PayPal asks the client to confirm this payment")
	}
	if o, oerr := a.Store.PayPalOrder(ch.PaymentIntent); oerr == nil && o.Status == "failed" {
		reason := "the payment was not completed"
		if err != nil {
			reason = strings.TrimPrefix(err.Error(), ErrPayPalDeclined.Error()+": ")
		}
		return a.payPalChargeFailed(co, inv, ch, reason)
	}
	if err != nil {
		slog.Warn("paypal: charge outcome not read", "order", ch.PaymentIntent, "err", err)
	}
	ch.Status = "processing" // held by PayPal, or to read again
	return nil
}

func (a *App) payPalChargeFailed(co *store.Company, inv *store.Invoice, ch *store.CardCharge, reason string) error {
	ch.Status, ch.Error = "failed", reason
	a.Store.UpdateCharge(ch.ID, ch.PaymentIntent, "failed", reason)
	a.logStripe(co, inv, store.StripeLog{Event: "charge.failed", Level: "error", Ref: ch.PaymentIntent, Amount: ch.Amount, Detail: ch.CardLabel + " — " + reason})
	a.Store.Audit(ch.CreatedBy, co.ID, "", "card.charge_failed", fmt.Sprintf("%s %s: %s", inv.Number, money.Format(ch.Amount, inv.Currency, "en"), reason))
	return fmt.Errorf("%w: %s", ErrChargeFailed, reason)
}

// followPayPalCharges finds out what became of the charges without outcome.
func (a *App) followPayPalCharges(ctx context.Context) {
	charges, err := a.Store.ProcessingPayPalCharges()
	if err != nil {
		return
	}
	for _, ch := range charges {
		co, err := a.Store.Company(ch.CompanyID)
		if err != nil || !co.HasPayPal() {
			continue
		}
		a.followPayPalCharge(ctx, co, ch.ID)
	}
}

func (a *App) followPayPalCharge(ctx context.Context, co *store.Company, chargeID int64) {
	ch, err := a.Store.Charge(chargeID)
	if err != nil {
		return
	}
	defer a.lockInvoice(ch.InvoiceID)()
	// read again: it may have been settled while waiting for the lock
	if ch, err = a.Store.Charge(chargeID); err != nil || ch.Status != "processing" {
		return
	}
	inv, err := a.Store.Invoice(co.ID, ch.InvoiceID)
	if err != nil {
		return
	}
	if ch.PaymentIntent != "" {
		err = a.settlePayPalCharge(ctx, co, inv, ch)
	} else {
		card, cerr := a.Store.Card(co.ID, inv.ClientID, ch.CardID)
		fresh := time.Since(time.Unix(ch.CreatedAt, 0)) < replayFor
		if cerr != nil || !fresh || inv.Status != store.StatusOpen || inv.Due() < ch.Amount {
			err = a.payPalChargeFailed(co, inv, ch, "PayPal never answered: check on PayPal that the client was not charged before charging again")
		} else {
			err = a.sendPayPalCharge(ctx, co, inv, card, ch)
		}
	}
	if errors.Is(err, ErrChargeFailed) && ch.Automatic {
		a.chargeFailed(ctx, co, inv, ch)
	}
}

// lockInvoice allows one payment at a time per invoice; it returns the unlock.
func (a *App) lockInvoice(id int64) func() {
	lk, _ := a.checkoutLocks.LoadOrStore(id, &sync.Mutex{})
	lk.(*sync.Mutex).Lock()
	return lk.(*sync.Mutex).Unlock
}
