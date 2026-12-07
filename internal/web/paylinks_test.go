package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/flocom/invoicer/internal/app"
	"github.com/flocom/invoicer/internal/store"
)

func TestPaymentLinks(t *testing.T) {
	e := newEnv(t)
	newFakeAPIs(t)
	pp := newFakePayPal(t)
	b := setupOwner(t, e)
	b.post("/companies/new", url.Values{"name": {"Alpha"}, "currency": {"EUR"}, "lang": {"en"}})
	e.app.Store.SetSetting("base_url", e.srv.URL)

	// a link needs a payment method that works
	b.get("/c/1/payment-links")
	b.must("No payment links")
	link := url.Values{"name": {"Website audit"}, "currency": {"EUR"}, "lang": {"fr"}, "due_days": {"10"}, "bank_account": {"auto"},
		"line_desc": {"Audit"}, "line_qty": {"1"}, "line_price": {"500"}, "line_tax": {"20"}, "notes": {"Merci"}}
	b.post("/c/1/payment-links/new", link)
	b.must("Choose at least one available payment method")

	e.app.Store.UpdateCompanyStripe(1, e.app.Box.Seal("sk_test_xxxxxxxxxxxxxxxxxxxx", "company:1:stripe"),
		e.app.Box.Seal("whsec_test", "company:1:stripe_whsec"), "we_1", "Test")
	b.post("/c/1/settings/paypal", url.Values{"paypal_client_id": {"cid"}, "paypal_secret": {"sec"}})
	b.must("PayPal is connected")
	b.post("/c/1/settings/bank/accounts", url.Values{"currency": {"EUR"}, "label": {"EUR account"}, "iban": {"FR7630006000011234567890189"}, "bic": {"AGRIFRPP"}})
	link.Set("card_payment", "1")
	link.Set("paypal_payment", "1")
	b.post("/c/1/payment-links/new", link)
	b.must("Payment link saved")

	b.must("card, PayPal, bank transfer")
	l, err := e.app.Store.PaymentLink(1, 1)
	if err != nil || l.Amount() != 60000 || len(l.Token) < 20 || !l.Active {
		t.Fatalf("link: %+v %v", l, err)
	}
	b.must(e.srv.URL + "/l/" + l.Token)

	// the public page, in the link's language
	anon := e.browser()
	anon.c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	anon.get("/l/" + l.Token)
	anon.must("Website audit")
	anon.must("600,00")
	anon.must("Vos coordonnées")
	anon.must(`value="paypal"`)
	anon.must(`value="bank"`)
	submit := func(f url.Values) *http.Response {
		t.Helper()
		f.Set("csrf", anon.csrf)
		req, _ := http.NewRequest("POST", e.srv.URL+"/l/"+l.Token, strings.NewReader(f.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", e.srv.URL)
		resp, err := anon.c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}
	payer := url.Values{"name": {"Globex SA"}, "contact_name": {"Marie Dupont"}, "email": {"ap@globex.test"},
		"address": {"Rue du Rhône 12\n1204 Genève\nSuisse"}, "tax_id": {"CHE-123"}}

	// missing details are asked again, nothing is created
	anon.post("/l/"+l.Token, url.Values{"name": {"Globex SA"}, "email": {"nope"}, "address": {"x"}, "method": {"card"}})
	anon.must("Indiquez une adresse e-mail valide")
	anon.must(`value="Globex SA"`)
	if list, _, _ := e.app.Store.Invoices(1, store.InvoiceFilter{Limit: 5}); len(list) != 0 {
		t.Fatalf("invoice made from an invalid form: %d", len(list))
	}

	// paying by PayPal: an issued invoice in the payer's name, sent to PayPal
	f := url.Values{"method": {"paypal"}}
	for k, v := range payer {
		f[k] = v
	}
	resp := submit(f)
	if loc := resp.Header.Get("Location"); resp.StatusCode != 303 || !strings.HasPrefix(loc, "/paypal/") {
		t.Fatalf("paypal redirect: %d %s", resp.StatusCode, loc)
	}
	list, _, _ := e.app.Store.Invoices(1, store.InvoiceFilter{Limit: 5})
	if len(list) != 1 {
		t.Fatalf("invoices: %d", len(list))
	}
	inv, _ := e.app.Store.Invoice(1, list[0].ID)
	buyer := inv.Buyer()
	if inv.Status != store.StatusOpen || inv.Number == "" || inv.Total != 60000 || inv.Lang != "fr" || inv.Notes != "Merci" ||
		!inv.CardPayment || !inv.PayPalPayment || inv.BankAccountID != store.BankNone || inv.DueDate != addDays(e.app.Today(), 10) {
		t.Fatalf("invoice: %+v", inv)
	}
	if buyer.Name != "Globex SA" || buyer.ContactName != "Marie Dupont" || buyer.Email != "ap@globex.test" || buyer.TaxID != "CHE-123" ||
		!strings.Contains(buyer.Address, "Genève") {
		t.Fatalf("buyer: %+v", buyer)
	}
	if got := strings.TrimPrefix(resp.Header.Get("Location"), "/paypal/"); got != inv.PublicToken {
		t.Fatalf("redirect token %s", got)
	}
	if len(pp.orders) != 0 {
		t.Fatal("the order is created by the PayPal page, not the form")
	}

	// the same payer by bank transfer: same client, invoice with the bank details
	f.Set("method", "bank")
	resp = submit(f)
	if loc := resp.Header.Get("Location"); !strings.HasPrefix(loc, "/i/") {
		t.Fatalf("bank redirect: %s", loc)
	}
	list, _, _ = e.app.Store.Invoices(1, store.InvoiceFilter{Limit: 5})
	bank, _ := e.app.Store.Invoice(1, list[0].ID)
	if len(list) != 2 || bank.ClientID != inv.ClientID || bank.BankAccountID != l.BankAccountID || !bank.RemindersEnabled {
		t.Fatalf("bank invoice: %d %+v", len(list), bank)
	}
	anon.get(strings.TrimPrefix(resp.Header.Get("Location"), e.srv.URL))
	anon.must("FR76")
	if cls, _ := e.app.Store.Clients(1, false, ""); len(cls) != 1 || !strings.Contains(cls[0].Notes, "Website audit") {
		t.Fatalf("clients: %d", len(cls))
	}

	// a payer with other details is a new client; an existing one is never changed
	f.Set("address", "Elsewhere 1\n75001 Paris\nFrance")
	f.Set("method", "card")
	resp = submit(f)
	if loc := resp.Header.Get("Location"); !strings.HasPrefix(loc, "/pay/") {
		t.Fatalf("card redirect (Stripe Checkout without a publishable key): %s", loc)
	}
	if cls, _ := e.app.Store.Clients(1, false, ""); len(cls) != 2 {
		t.Fatalf("clients: %d", len(cls))
	}

	// the owner sees the invoices made from the link and where they come from
	b.get("/c/1/payment-links/1")
	b.must(inv.Number)
	b.must(bank.Number)
	b.get("/c/1/payment-links")
	b.must("0 / 3")

	// abandoned online payments are voided after 7 days, not bank transfers
	e.app.Store.DB.Exec(`UPDATE invoices SET created_at = ?`, time.Now().Add(-app.AbandonedAfter-time.Hour).Unix())
	e.app.VoidAbandonedLinkInvoices(t.Context())
	if got, _ := e.app.Store.Invoice(1, inv.ID); got.Status != store.StatusVoid {
		t.Fatalf("abandoned paypal invoice: %s", got.Status)
	}
	if got, _ := e.app.Store.Invoice(1, bank.ID); got.Status != store.StatusOpen {
		t.Fatalf("bank transfer invoice: %s", got.Status)
	}

	// a disabled link no longer makes invoices
	b.post("/c/1/payment-links/1/toggle", nil)
	b.must("The link is disabled")
	anon.get("/l/" + l.Token)
	anon.must("plus disponible")
	resp = submit(f)
	if resp.StatusCode != http.StatusGone {
		t.Fatalf("disabled link: %d", resp.StatusCode)
	}

	// deleting keeps the invoices
	b.post("/c/1/payment-links/1/delete", nil)
	b.must("Payment link deleted")
	if list, _, _ = e.app.Store.Invoices(1, store.InvoiceFilter{Limit: 5}); len(list) != 3 {
		t.Fatalf("invoices after deleting the link: %d", len(list))
	}
	anon.get("/l/" + l.Token)
	if anon.status != 404 {
		t.Fatalf("deleted link page: %d", anon.status)
	}
}
