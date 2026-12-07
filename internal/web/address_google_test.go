package web

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/flocom/invoicer/internal/geo"
)

// Google address suggestions everywhere an address is typed: client form,
// the "+ Client" dialog of invoice forms, and payment link pages.
func TestGoogleAddressAutocomplete(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	g := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		if r.Header.Get("X-Goog-Api-Key") != "gkey" {
			w.WriteHeader(403)
			return
		}
		switch {
		case r.Method == "POST" && r.URL.Path == "/v1/places:autocomplete":
			var body map[string]any
			b, _ := io.ReadAll(r.Body)
			json.Unmarshal(b, &body)
			io.WriteString(w, `{"suggestions":[{"placePrediction":{"placeId":"ChIJplace0001","text":{"text":"Rue du Rhône 12, Genève, Suisse ` + body["languageCode"].(string) + `"}}}]}`)
		case r.Method == "GET" && r.URL.Path == "/v1/places/ChIJplace0001":
			io.WriteString(w, `{"formattedAddress":"Rue du Rhône 12, 1204 Genève, Suisse"}`)
		default:
			w.WriteHeader(404)
		}
	}))
	defer g.Close()
	old := geo.GoogleBase
	geo.GoogleBase = g.URL
	defer func() { geo.GoogleBase = old }()

	e := newEnv(t)
	b := setupOwner(t, e)
	b.post("/companies/new", url.Values{"name": {"Alpha"}, "currency": {"EUR"}, "lang": {"en"}})
	if err := e.app.SaveAddressConfig(false, geo.ProviderGoogle, "gkey", false); err != nil {
		t.Fatal(err)
	}

	// the invoice form's "+ Client" dialog and the client form
	b.post("/c/1/clients/new", url.Values{"name": {"Globex"}, "lang": {"en"}})
	b.get("/c/1/clients/new")
	b.must(`name="address" rows="3" maxlength="1000" data-address autocomplete="off"`)
	b.get("/c/1/invoices/new")
	b.must(`id="qc_address" name="address" rows="3" maxlength="1000" data-address`)
	b.get("/api/address?q=Rue+du+Rhone+12&s=abcdefgh12&lang=fr")
	if !strings.Contains(b.last, "ChIJplace0001") || !strings.Contains(b.last, "Powered by Google") || !strings.Contains(b.last, "Suisse fr") {
		t.Fatalf("admin suggestions: %s", b.last)
	}
	b.get("/api/address/place?id=ChIJplace0001&s=abcdefgh12")
	if !strings.Contains(b.last, `"lines":["Rue du Rhône 12","1204 Genève","Suisse"]`) {
		t.Fatalf("admin place: %s", b.last)
	}

	// a payment link page, in the link's language
	e.app.Store.SetSetting("base_url", e.srv.URL)
	b.post("/c/1/settings/bank/accounts", url.Values{"currency": {"EUR"}, "label": {"EUR"}, "iban": {"FR7630006000011234567890189"}, "bic": {"AGRIFRPP"}})
	b.post("/c/1/payment-links/new", url.Values{"name": {"Audit"}, "currency": {"EUR"}, "lang": {"fr"}, "due_days": {"0"}, "bank_account": {"auto"},
		"line_desc": {"Audit"}, "line_qty": {"1"}, "line_price": {"100"}, "line_tax": {"0"}})
	b.must("Payment link saved")
	l, _ := e.app.Store.PaymentLink(1, 1)
	anon := e.browser()
	anon.get("/l/" + l.Token)
	anon.must(`data-address="/l/` + l.Token + `/address"`)
	anon.get("/l/" + l.Token + "/address?q=Rue+du+Rhone+12+bis&s=abcdefgh34")
	if !strings.Contains(anon.last, "ChIJplace0001") || !strings.Contains(anon.last, "Suisse fr") {
		t.Fatalf("public suggestions: %s", anon.last)
	}
	anon.get("/l/" + l.Token + "/address/place?id=ChIJplace0001&s=abcdefgh34")
	if !strings.Contains(anon.last, `"lines":["Rue du Rhône 12","1204 Genève","Suisse"]`) {
		t.Fatalf("public place: %s", anon.last)
	}

	// a wrong or disabled link gives nothing, and Google is not called
	mu.Lock()
	before := calls
	mu.Unlock()
	anon.get("/l/nope/address?q=Rue+du+Rhone+13")
	if anon.status != 404 {
		t.Fatalf("unknown link: %d", anon.status)
	}
	b.post("/c/1/payment-links/1/toggle", nil)
	anon.get("/l/" + l.Token + "/address?q=Rue+du+Rhone+14")
	if anon.status != 404 {
		t.Fatalf("disabled link: %d", anon.status)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != before {
		t.Fatalf("google called for a dead link: %d", calls-before)
	}
}
