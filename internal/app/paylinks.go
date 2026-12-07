package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/flocom/invoicer/internal/i18n"
	"github.com/flocom/invoicer/internal/security"
	"github.com/flocom/invoicer/internal/store"
)

// Payer is what someone types on a payment link page.
type Payer struct {
	Name    string // person or company invoiced
	Contact string
	Email   string
	Address string
	TaxID   string
}

// Payment methods a payer picks on a payment link page.
const (
	LinkCard   = "card"
	LinkPayPal = "paypal"
	LinkBank   = "bank"
)

// LinkLang is the language of a link's page and invoices.
func LinkLang(co *store.Company, l *store.PaymentLink) string {
	return i18n.Norm(firstNonEmpty(l.Lang, co.DefaultLang))
}

// LinkMethods returns the methods a link can be paid with now, in order.
func (a *App) LinkMethods(co *store.Company, l *store.PaymentLink) []string {
	var out []string
	// by card: with Stripe, or with PayPal's card form when Stripe is not used
	if (l.CardPayment && co.HasStripe()) || (l.PayPalPayment && co.HasPayPal() && co.PayPalCard) {
		out = append(out, LinkCard)
	}
	if l.PayPalPayment && co.HasPayPal() {
		out = append(out, LinkPayPal)
	}
	if a.Store.ResolveBank(co.ID, l.BankAccountID, l.Currency) != nil {
		out = append(out, LinkBank)
	}
	return out
}

// AbandonedAfter is how long an invoice made from a payment link waits for
// its online payment before it is voided.
const AbandonedAfter = 7 * 24 * time.Hour

// InvoiceFromLink issues the invoice of a payer who filled in a payment link
// page. Paying online, the invoice offers the card and PayPal (not the bank
// transfer, so that it can be voided if the payer leaves); choosing the bank
// transfer, it offers every method of the link and is e-mailed to the payer.
func (a *App) InvoiceFromLink(ctx context.Context, co *store.Company, l *store.PaymentLink, p Payer, method string) (*store.Invoice, error) {
	if !l.Active || len(l.Lines) == 0 {
		return nil, errors.New("this payment link is not available")
	}
	ok := false
	for _, m := range a.LinkMethods(co, l) {
		ok = ok || m == method
	}
	if !ok {
		return nil, errors.New("this payment method is not available")
	}
	lang := LinkLang(co, l)
	cl := a.Store.LinkClient(co.ID, p.Name, p.Email, p.Address, p.TaxID)
	if cl == nil {
		cl = &store.Client{CompanyID: co.ID, Name: p.Name, ContactName: p.Contact, Email: p.Email, Address: p.Address, TaxID: p.TaxID,
			Lang: lang, Currency: l.Currency, Notes: i18n.T(lang, "paylink.client_note", l.Name)}
		if err := a.Store.SaveClient(cl); err != nil {
			return nil, err
		}
	}
	today := a.Today()
	due, _ := time.Parse("2006-01-02", today)
	lines := make([]store.Line, len(l.Lines))
	for i, ln := range l.Lines {
		lines[i] = store.Line{Description: ln.Description, Quantity: ln.Quantity, UnitPrice: ln.UnitPrice, TaxBP: ln.TaxBP}
	}
	inv := &store.Invoice{CompanyID: co.ID, ClientID: cl.ID, Currency: l.Currency, Lang: lang, IssueDate: today,
		DueDate: due.AddDate(0, 0, l.DueDays).Format("2006-01-02"), Notes: l.Notes, PublicToken: security.Token(24),
		CardPayment: l.CardPayment && co.HasStripe(), PayPalPayment: l.PayPalPayment && co.HasPayPal(), BankAccountID: store.BankNone, Lines: lines}
	if method == LinkBank {
		inv.BankAccountID, inv.RemindersEnabled = l.BankAccountID, true
	}
	if err := a.Store.SaveDraft(inv); err != nil {
		return nil, err
	}
	if err := a.Store.SetInvoicePaymentLink(co.ID, inv.ID, l.ID); err != nil {
		return nil, err
	}
	issued, err := a.Store.Issue(co.ID, inv.ID)
	if err != nil {
		return nil, err
	}
	a.Store.Audit(0, co.ID, "", "paylink.invoice", fmt.Sprintf("%s → %s (%s)", l.Name, issued.Number, method))
	if method == LinkBank && co.HasResend() {
		if err := a.SendInvoiceEmail(ctx, co, issued, "invoice", "", 0, "paylink-"+issued.PublicToken); err != nil {
			slog.Warn("payment link: e-mailing the invoice", "invoice", issued.ID, "err", err)
		}
	}
	return issued, nil
}

// VoidAbandonedLinkInvoices voids the invoices made from a payment link to be
// paid online whose payer left without paying.
func (a *App) VoidAbandonedLinkInvoices(ctx context.Context) {
	list, err := a.Store.AbandonedLinkInvoices(time.Now().Add(-AbandonedAfter).Unix())
	if err != nil {
		slog.Error("abandoned payment link invoices", "err", err)
		return
	}
	for _, inv := range list {
		co, err := a.Store.Company(inv.CompanyID)
		if err != nil {
			continue
		}
		if err := a.Store.Void(co.ID, inv.ID); err != nil {
			continue
		}
		a.ExpireSessions(ctx, co, inv.ID, "")
		a.Store.Audit(0, co.ID, "", "invoice.void", inv.Number+" (payment link, not paid)")
	}
}
