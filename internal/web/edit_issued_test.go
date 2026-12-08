package web

import (
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/flocom/invoicer/internal/store"
)

// An issued invoice can be changed until something is paid on it: it keeps
// its number, takes the client's details again and drops PayPal orders
// started for the old amount.
func TestEditIssuedInvoice(t *testing.T) {
	e := newEnv(t)
	b := setupOwner(t, e)
	b.post("/companies/new", url.Values{"name": {"Alpha"}, "currency": {"EUR"}, "lang": {"en"}})
	b.post("/c/1/clients/new", url.Values{"name": {"Globex"}, "address": {"Old street 1"}, "lang": {"en"}})
	b.post("/c/1/clients/new", url.Values{"name": {"Initech"}, "address": {"New road 2"}, "lang": {"en"}})
	today := e.app.Today()
	due := time.Now().AddDate(0, 0, 30).Format("2006-01-02")
	form := func(client, price, issue string, action string) url.Values {
		return url.Values{"client_id": {client}, "currency": {"EUR"}, "lang": {"en"}, "issue_date": {issue}, "due_date": {due},
			"line_desc": {"Work"}, "line_qty": {"1"}, "line_price": {price}, "line_tax": {"20"}, "action": {action}}
	}
	b.post("/c/1/invoices/new", form("1", "100", today, "issue"))
	inv, _ := e.app.Store.Invoice(1, 1)
	if inv.Status != store.StatusOpen || inv.Total != 12000 {
		t.Fatalf("issued: %+v", inv)
	}
	number := inv.Number
	e.app.Store.SavePayPalOrder(store.PayPalOrder{ID: "OLDORDER", CompanyID: 1, InvoiceID: 1, Amount: 12000, Currency: "EUR"})

	b.get("/c/1/invoices/1")
	b.must(`href="/c/1/invoices/1/edit"`)
	b.get("/c/1/invoices/1/edit")
	b.must("Edit invoice " + number)
	b.must("it keeps the number " + number)
	b.must("Save changes")

	// the issue date stays in the year of the number
	b.post("/c/1/invoices/1/edit", form("1", "100", strconv.Itoa(time.Now().Year()-1)+"-06-01", "save"))
	b.must("must stay in the year of the invoice number")

	// new amount and client, same number
	b.post("/c/1/invoices/1/edit", form("2", "250", today, "save"))
	b.must("Invoice updated")
	inv, _ = e.app.Store.Invoice(1, 1)
	if inv.Number != number || inv.Status != store.StatusOpen || inv.Total != 30000 || inv.ClientID != 2 ||
		inv.Buyer().Name != "Initech" || inv.Buyer().Address != "New road 2" {
		t.Fatalf("edited: %+v %+v", inv, inv.Buyer())
	}
	if o, _ := e.app.Store.PayPalOrder("OLDORDER"); o.Status != "failed" {
		t.Fatalf("PayPal order of the old amount: %s", o.Status)
	}
	if _, err := e.app.ApplyPayPalOrder(t.Context(), mustCompany(t, e), "OLDORDER"); err == nil {
		t.Fatal("an order of the old amount must not be captured")
	}

	// once something is paid, it is frozen
	b.post("/c/1/invoices/1/payments", url.Values{"amount": {"10"}, "paid_on": {today}, "method": {"transfer"}})
	if inv, _ = e.app.Store.Invoice(1, 1); inv.AmountPaid == 0 {
		t.Fatal("payment not recorded")
	}
	b.get("/c/1/invoices/1")
	if b.status != 200 || strings.Contains(b.last, `href="/c/1/invoices/1/edit"`) {
		t.Fatal("a partly paid invoice offers editing")
	}
	b.post("/c/1/invoices/1/edit", form("2", "999", today, "save"))
	b.must("Only unpaid invoices can be edited")
	if inv, _ = e.app.Store.Invoice(1, 1); inv.Total != 30000 {
		t.Fatalf("a paid invoice was changed: %d", inv.Total)
	}
}

func mustCompany(t *testing.T, e *env) *store.Company {
	co, err := e.app.Store.Company(1)
	if err != nil {
		t.Fatal(err)
	}
	return co
}
