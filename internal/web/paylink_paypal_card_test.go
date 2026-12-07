package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/flocom/invoicer/internal/store"
)

// Without Stripe, a payment link still offers the card, through PayPal's
// card form on the invoice page (not only the PayPal button).
func TestPaymentLinkCardThroughPayPal(t *testing.T) {
	e := newEnv(t)
	newFakePayPal(t)
	b := setupOwner(t, e)
	b.post("/companies/new", url.Values{"name": {"Alpha"}, "currency": {"EUR"}, "lang": {"en"}})
	e.app.Store.SetSetting("base_url", e.srv.URL)
	b.post("/c/1/settings/paypal", url.Values{"paypal_client_id": {"cid"}, "paypal_secret": {"sec"}, "paypal_card": {"1"}})
	b.must("PayPal is connected")
	b.post("/c/1/payment-links/new", url.Values{"name": {"Audit"}, "currency": {"EUR"}, "lang": {"en"}, "due_days": {"0"},
		"bank_account": {"none"}, "paypal_payment": {"1"}, "line_desc": {"Audit"}, "line_qty": {"1"}, "line_price": {"100"}, "line_tax": {"0"}})
	b.must("Payment link saved")
	b.must("The page offers: card, PayPal")
	l, _ := e.app.Store.PaymentLink(1, 1)

	anon := e.browser()
	anon.c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	anon.get("/l/" + l.Token)
	anon.must(`value="card"`)
	anon.must(`value="paypal"`)
	f := url.Values{"csrf": {anon.csrf}, "name": {"Globex"}, "email": {"ap@globex.test"}, "address": {"1 Main St\nLyon"}, "method": {"card"}}
	req, _ := http.NewRequest("POST", e.srv.URL+"/l/"+l.Token, strings.NewReader(f.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", e.srv.URL)
	resp, err := anon.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc := resp.Header.Get("Location")
	list, _, _ := e.app.Store.Invoices(1, store.InvoiceFilter{Limit: 1})
	if len(list) != 1 || loc != "/i/"+list[0].PublicToken+"#pay-card" {
		t.Fatalf("card through PayPal: %d %s", len(list), loc)
	}
	anon.get(strings.TrimSuffix(loc, "#pay-card"))
	anon.must(`id="pp-card-number"`)
	anon.must(`data-paypal-order="/paypal/` + list[0].PublicToken + `/order"`)
	anon.must("https://www.paypal.com/sdk/js?")
}
