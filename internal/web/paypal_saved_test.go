package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/flocom/invoicer/internal/store"
)

// payPalSchedule sets up a company with PayPal only, and a recurring invoice
// charged automatically whose first invoice is issued today.
func payPalSchedule(t *testing.T, e *env) *browser {
	b := setupOwner(t, e)
	b.post("/companies/new", url.Values{"name": {"Alpha"}, "currency": {"EUR"}, "lang": {"en"}})
	e.app.Store.SetSetting("base_url", e.srv.URL)
	b.post("/c/1/clients/new", url.Values{"name": {"Mine"}, "lang": {"en"}})
	b.post("/c/1/settings/paypal", url.Values{"paypal_client_id": {"cid"}, "paypal_secret": {"sec"}, "paypal_card": {"1"}})
	b.post("/c/1/recurring/new", scheduleForm(e, "1"))
	return b
}

func scheduleForm(e *env, auto string) url.Values {
	return url.Values{"name": {"Hosting"}, "client_id": {"1"}, "currency": {"EUR"}, "interval_count": {"1"}, "interval_unit": {"month"},
		"next_run": {e.app.Today()}, "due_days": {"30"}, "line_desc": {"Hosting"}, "line_qty": {"1"}, "line_price": {"50"}, "line_tax": {"0"},
		"paypal_payment": {"1"}, "auto_charge": {auto}}
}

// payWallet pays an invoice with a PayPal account, up to the return page.
func payWallet(t *testing.T, e *env, pp *fakePayPal, inv *store.Invoice) string {
	t.Helper()
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Get(e.srv.URL + "/paypal/" + inv.PublicToken)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	_, id, ok := strings.Cut(resp.Header.Get("Location"), "token=")
	if !ok {
		t.Fatalf("not sent to PayPal: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	pp.approve(id)
	if resp, err = c.Get(e.srv.URL + "/paypal/" + inv.PublicToken + "/return?token=" + id); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return id
}

func invoiceN(t *testing.T, e *env, id int64) *store.Invoice {
	t.Helper()
	inv, err := e.app.Store.Invoice(1, id)
	if err != nil {
		t.Fatalf("invoice %d: %v", id, err)
	}
	return inv
}

// The PayPal account used to pay a recurring invoice is saved, then charged
// for the next ones without the client.
func TestPayPalAccountSavedAndCharged(t *testing.T) {
	e := newEnv(t)
	pp := newFakePayPal(t)
	b := payPalSchedule(t, e)
	first := invoiceN(t, e, 1)
	if !first.AutoCharge || first.Status != store.StatusOpen {
		t.Fatalf("first invoice, nothing saved yet: %+v", first)
	}
	anon := e.browser()
	anon.get("/i/" + first.PublicToken)
	anon.must("you allow Alpha to charge your PayPal account for your next invoices")
	payWallet(t, e, pp, first)
	card, err := e.app.Store.DefaultCard(1, 1)
	if err != nil || !card.IsPayPal() || card.Label() != "PayPal (pat@mine.test)" || card.PaymentMethod != "tok-ORDER1" {
		t.Fatalf("PayPal account not saved: %+v %v", card, err)
	}
	b.get("/c/1/clients/1")
	b.must("PayPal (pat@mine.test)")

	// next period: charged by itself
	b.get("/c/1/recurring/1")
	b.must("Generate and charge the card")
	b.post("/c/1/recurring/1/run", url.Values{"mode": {"charge"}})
	if inv := invoiceN(t, e, 2); inv.Status != store.StatusPaid {
		t.Fatalf("not charged: %s", inv.Status)
	}
	if len(pp.charges) != 1 || pp.charges[0]["token"] != "tok-ORDER1" || pp.charges[0]["card"] != false ||
		pp.charges[0]["credential"].(map[string]string)["payment_initiator"] != "MERCHANT" {
		t.Fatalf("charge request: %v", pp.charges)
	}
	if ch, _ := e.app.Store.InvoiceCharges(2); len(ch) != 1 || ch[0].Status != "succeeded" || !ch[0].Automatic || ch[0].Provider != "paypal" {
		t.Fatalf("charge: %+v", ch)
	}
	if pays, _ := e.app.Store.Payments(2); len(pays) != 1 || pays[0].Method != "paypal" || pays[0].Amount != 5000 {
		t.Fatalf("payment: %+v", pays)
	}

	// refused: the invoice stays to pay, the reason is shown
	pp.chargeFail = "INSTRUMENT_DECLINED"
	b.post("/c/1/recurring/1/run", url.Values{"mode": {"charge"}})
	if inv := invoiceN(t, e, 3); inv.Status != store.StatusOpen || inv.AmountPaid != 0 {
		t.Fatalf("refused charge: %+v", inv)
	}
	b.get("/c/1/invoices/3")
	b.must("INSTRUMENT_DECLINED")
	pp.chargeFail = ""

	// paid by hand: the new token replaces the old one, here and on PayPal
	id := payWallet(t, e, pp, invoiceN(t, e, 3))
	if cards, _ := e.app.Store.Cards(1, 1); len(cards) != 1 || cards[0].PaymentMethod != "tok-"+id || len(pp.deleted) != 1 || pp.deleted[0] != "tok-ORDER1" {
		t.Fatalf("same account saved twice: %+v, deleted %v", cards, pp.deleted)
	}

	// the client removes the authorization in their PayPal account
	hook := func(body string) {
		req, _ := http.NewRequest("POST", e.srv.URL+"/webhooks/paypal/"+payPalPID(t, e), strings.NewReader(body))
		req.Header.Set("Paypal-Transmission-Sig", "good")
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("webhook: %v %v", resp, err)
		}
		resp.Body.Close()
	}
	pp.hooks["WHX"] = "x"
	e.app.Store.SetPayPalWebhook(1, "WHX")
	hook(`{"id":"E1","event_type":"VAULT.PAYMENT-TOKEN.DELETED","resource":{"id":"tok-` + id + `"}}`)
	if cards, _ := e.app.Store.Cards(1, 1); len(cards) != 0 {
		t.Fatalf("still saved: %+v", cards)
	}
	// earlier webhooks get the new events, once
	e.app.ReconcilePayPal(context.Background())
	e.app.ReconcilePayPal(context.Background())
	if pp.patched != 1 {
		t.Fatalf("webhook updated %d times", pp.patched)
	}
}

func payPalPID(t *testing.T, e *env) string {
	co, err := e.app.Store.Company(1)
	if err != nil {
		t.Fatal(err)
	}
	return co.PublicID
}

// A card typed in PayPal's card fields is saved too, also when PayPal gives
// its token only after the payment; the user can charge or delete it.
func TestPayPalCardSavedLater(t *testing.T) {
	e := newEnv(t)
	pp := newFakePayPal(t)
	pp.vaultLate = true
	b := payPalSchedule(t, e)
	inv := invoiceN(t, e, 1)
	anon := e.browser()
	anon.get("/i/" + inv.PublicToken)
	_, out := anon.postJS("/paypal/"+inv.PublicToken+"/order", "")
	id := out["id"]
	pp.approve(id)
	anon.postJS("/paypal/"+inv.PublicToken+"/capture", "order="+id)
	if invoiceN(t, e, 1).Status != store.StatusPaid {
		t.Fatal("not paid")
	}
	if cards, _ := e.app.Store.Cards(1, 1); len(cards) != 0 {
		t.Fatalf("no token yet: %+v", cards)
	}
	pp.mu.Lock()
	pp.source[id] = savedSource(id, true, false)
	pp.mu.Unlock()
	e.app.ReconcilePayPal(context.Background())
	card, err := e.app.Store.DefaultCard(1, 1)
	if err != nil || card.Label() != "Visa •••• 1111 (02/2031) · PayPal" {
		t.Fatalf("card: %+v %v", card, err)
	}
	b.post("/c/1/recurring/1/run", url.Values{"mode": {"none"}})
	b.get("/c/1/invoices/2")
	b.must("Visa •••• 1111 (02/2031) · PayPal")
	b.post("/c/1/invoices/2/charge", url.Values{"card": {itoa(card.ID)}})
	if invoiceN(t, e, 2).Status != store.StatusPaid || pp.charges[0]["card"] != true ||
		pp.charges[0]["credential"].(map[string]string)["payment_type"] != "RECURRING" {
		t.Fatalf("charge: %v", pp.charges)
	}
	b.post("/c/1/clients/1/cards/"+itoa(card.ID)+"/delete", nil)
	if len(pp.deleted) != 1 {
		t.Fatal("not deleted on PayPal")
	}
}

// PayPal takes the money but its answer is lost: the client is never charged
// twice, and the payment is found again.
func TestPayPalChargeWithoutAnswer(t *testing.T) {
	e := newEnv(t)
	pp := newFakePayPal(t)
	b := payPalSchedule(t, e)
	payWallet(t, e, pp, invoiceN(t, e, 1))
	card, _ := e.app.Store.DefaultCard(1, 1)

	pp.chargeDrop = 2 // the call and its immediate retry
	b.post("/c/1/recurring/1/run", url.Values{"mode": {"charge"}})
	if ch, _ := e.app.Store.InvoiceCharges(2); len(ch) != 1 || ch[0].Status != "processing" {
		t.Fatalf("unknown outcome: %+v", ch)
	}
	// charging again meanwhile is refused
	b.post("/c/1/invoices/2/charge", url.Values{"card": {itoa(card.ID)}})
	if ch, _ := e.app.Store.InvoiceCharges(2); len(ch) != 1 {
		t.Fatalf("charged again: %+v", ch)
	}
	e.app.ReconcilePayPal(context.Background())
	if invoiceN(t, e, 2).Status != store.StatusPaid || len(pp.charges) != 1 {
		t.Fatalf("status %s, %d charges", invoiceN(t, e, 2).Status, len(pp.charges))
	}

	// PayPal forgets request ids after 6 hours: never asked again after that
	pp.chargeDrop = 2
	b.post("/c/1/recurring/1/run", url.Values{"mode": {"charge"}})
	e.app.Store.DB.Exec(`UPDATE card_charges SET created_at = ? WHERE invoice_id = 3`, time.Now().Add(-6*time.Hour).Unix())
	e.app.ReconcilePayPal(context.Background())
	if ch, _ := e.app.Store.InvoiceCharges(3); ch[0].Status != "failed" || !strings.Contains(ch[0].Error, "check on PayPal") || len(pp.charges) != 2 {
		t.Fatalf("old charge: %+v (%d charges)", ch[0], len(pp.charges))
	}
}

// A recurring invoice keeps the payment method without any setting, a
// one-off invoice does not. Without automatic charging, nothing is charged.
func TestPayPalSavedWithoutSetting(t *testing.T) {
	e := newEnv(t)
	pp := newFakePayPal(t)
	b := payPalSchedule(t, e)
	form := scheduleForm(e, "")
	form.Set("next_run", tomorrow())
	b.post("/c/1/recurring/1", form)
	if r, _ := e.app.Store.Recurring(1, 1); r.AutoCharge {
		t.Fatal("automatic charging should be off")
	}
	payWallet(t, e, pp, invoiceN(t, e, 1))
	if _, err := e.app.Store.DefaultCard(1, 1); err != nil {
		t.Fatal("payment method of a recurring invoice not saved")
	}
	b.post("/c/1/recurring/1/run", url.Values{"mode": {""}})
	if invoiceN(t, e, 2).Status != store.StatusOpen || len(pp.charges) != 0 {
		t.Fatal("charged although automatic charging is off")
	}

	b.post("/c/1/invoices/new", url.Values{"client_id": {"1"}, "currency": {"EUR"}, "lang": {"en"}, "issue_date": {e.app.Today()},
		"due_date": {tomorrow()}, "line_desc": {"Work"}, "line_qty": {"1"}, "line_price": {"80"}, "line_tax": {"0"}, "action": {"issue"}, "paypal_payment": {"1"}})
	once := invoiceN(t, e, 3)
	anon := e.browser()
	anon.get("/i/" + once.PublicToken)
	if strings.Contains(anon.last, "you allow Alpha") {
		t.Fatal("a one-off invoice saves nothing")
	}
	if id := payWallet(t, e, pp, once); pp.source[id] != nil {
		t.Fatal("one-off payment saved")
	}
}

// An account not allowed to save payment methods still gets paid, and the
// owner is told why nothing is saved.
func TestPayPalVaultNotEnabled(t *testing.T) {
	e := newEnv(t)
	pp := newFakePayPal(t)
	b := payPalSchedule(t, e)
	pp.vaultOff = true
	payWallet(t, e, pp, invoiceN(t, e, 1))
	if invoiceN(t, e, 1).Status != store.StatusPaid {
		t.Fatal("the client must be able to pay")
	}
	if cards, _ := e.app.Store.Cards(1, 1); len(cards) != 0 {
		t.Fatalf("saved: %+v", cards)
	}
	b.get("/c/1/invoices/1")
	b.must("PayPal refused to save the payment method")
	b.must("PERMISSION_DENIED")
}

// The client is e-mailed a link to pay when PayPal refuses the charge.
func TestPayPalChargeRefusedEmail(t *testing.T) {
	e := newEnv(t)
	api := newFakeAPIs(t)
	pp := newFakePayPal(t)
	b := payPalSchedule(t, e)
	payWallet(t, e, pp, invoiceN(t, e, 1))
	b.post("/c/1/clients/1/edit", url.Values{"name": {"Mine"}, "email": {"ap@mine.test"}, "lang": {"en"}})
	e.app.Store.DB.Exec(`UPDATE companies SET resend_key = ?, email_from = 'billing@alpha.test' WHERE id = 1`,
		e.app.Box.Seal("re_x", "company:1:resend"))
	pp.chargeFail = "INSTRUMENT_DECLINED"
	b.post("/c/1/recurring/1/run", url.Values{"mode": {"charge"}})
	inv := invoiceN(t, e, 2)
	api.mu.Lock()
	defer api.mu.Unlock()
	for _, m := range api.mails {
		text, _ := m["text"].(string)
		if strings.Contains(text, "to your saved payment method PayPal (pat@mine.test)") {
			if !strings.Contains(text, "/i/"+inv.PublicToken) || strings.Contains(text, "/card/") {
				t.Fatalf("links: %s", text)
			}
			return
		}
	}
	t.Fatalf("no e-mail about the refused charge: %v", api.mails)
}

// A Stripe key without access to customers cannot save the card, but the
// client still pays a recurring invoice in the card form.
func TestRecurringCardFormWithoutCustomers(t *testing.T) {
	e := newEnv(t)
	api := newFakeAPIs(t)
	api.noCust = true
	b := setupOwner(t, e)
	b.post("/companies/new", url.Values{"name": {"Alpha"}, "currency": {"EUR"}, "lang": {"en"}})
	e.app.Store.SetSetting("base_url", e.srv.URL)
	e.app.Store.UpdateCompanyStripe(1, e.app.Box.Seal("sk_test_xxxxxxxxxxxxxxxxxxxx", "company:1:stripe"),
		e.app.Box.Seal("whsec", "company:1:stripe_whsec"), "we_1", "Test")
	b.post("/c/1/settings/stripe/form", url.Values{"stripe_publishable": {"pk_test_aaaaaaaaaaaaaaaaaaaaaaaa"}})
	b.post("/c/1/clients/new", url.Values{"name": {"Mine"}, "lang": {"en"}})
	form := scheduleForm(e, "")
	form.Set("card_payment", "1")
	b.post("/c/1/recurring/new", form)
	inv := invoiceN(t, e, 1)
	anon := e.browser()
	anon.get("/i/" + inv.PublicToken)
	anon.must(`data-save="1"`)
	if code, out := anon.postJS("/pay/"+inv.PublicToken+"/intent", ""); code != 200 || out["clientSecret"] == "" {
		t.Fatalf("intent: %d %v", code, out)
	}
	// Stripe.js refuses a payment that does not match what the form was told
	if f := api.intents["pi_form_1"]; f.Get("setup_future_usage") != "off_session" || f.Get("customer") != "" {
		t.Fatalf("intent: %v", f)
	}
}
