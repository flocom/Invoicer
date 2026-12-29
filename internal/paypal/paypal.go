// Package paypal is a minimal client for the PayPal REST API (Orders v2):
// the client approves an order on PayPal's own page — with their PayPal
// account or with a bank card — and the order is then captured.
package paypal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

var client = &http.Client{Timeout: 30 * time.Second}

// API roots (tests point them to a fake server).
var (
	LiveBase    = "https://api-m.paypal.com"
	SandboxBase = "https://api-m.sandbox.paypal.com"
)

// Credentials of a PayPal REST app (developer.paypal.com → Apps & Credentials).
type Credentials struct {
	ClientID string
	Secret   string
	Sandbox  bool
}

func (c Credentials) base() string {
	if c.Sandbox {
		return SandboxBase
	}
	return LiveBase
}

type Error struct {
	Status  int
	Name    string // e.g. UNPROCESSABLE_ENTITY, INVALID_CLIENT
	Issue   string // e.g. ORDER_ALREADY_CAPTURED, INSTRUMENT_DECLINED
	Message string
	DebugID string // PayPal's reference of the call, asked for by its support
}

func (e *Error) Error() string {
	msg := e.Message
	if e.Issue != "" {
		msg += " (" + e.Issue + ")"
	}
	if e.DebugID != "" {
		return fmt.Sprintf("paypal: %s (HTTP %d, debug_id %s)", msg, e.Status, e.DebugID)
	}
	return fmt.Sprintf("paypal: %s (HTTP %d)", msg, e.Status)
}

// HasIssue tells an API error carrying this issue code.
func HasIssue(err error, issue string) bool {
	var pe *Error
	return errors.As(err, &pe) && pe.Issue == issue
}

// ---------- access tokens ----------

type token struct {
	value   string
	expires time.Time
}

var (
	tokensMu sync.Mutex
	tokens   = map[[32]byte]token{}
)

func tokenKey(c Credentials) [32]byte {
	return sha256.Sum256([]byte(c.base() + "\x00" + c.ClientID + "\x00" + c.Secret))
}

func accessToken(ctx context.Context, c Credentials) (string, error) {
	k := tokenKey(c)
	tokensMu.Lock()
	t, ok := tokens[k]
	tokensMu.Unlock()
	if ok && time.Until(t.expires) > time.Minute {
		return t.value, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base()+"/v1/oauth2/token",
		strings.NewReader(url.Values{"grant_type": {"client_credentials"}}.Encode()))
	if err != nil {
		return "", err
	}
	req.SetBasicAuth(c.ClientID, c.Secret)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := do(req, &out); err != nil {
		var pe *Error
		if errors.As(err, &pe) && (pe.Status == 401 || pe.Status == 400) {
			return "", errors.New("PayPal refused these credentials (check the client ID, the secret and live/sandbox mode)")
		}
		return "", err
	}
	if out.AccessToken == "" {
		return "", errors.New("paypal: no access token")
	}
	tokensMu.Lock()
	tokens[k] = token{value: out.AccessToken, expires: time.Now().Add(time.Duration(out.ExpiresIn) * time.Second)}
	tokensMu.Unlock()
	return out.AccessToken, nil
}

// Verify checks the credentials by getting an access token.
func Verify(ctx context.Context, c Credentials) error {
	_, err := accessToken(ctx, c)
	return err
}

func do(req *http.Request, out any) error {
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode >= 300 {
		var e struct {
			Name             string `json:"name"`
			Message          string `json:"message"`
			Error            string `json:"error"`
			ErrorDescription string `json:"error_description"`
			DebugID          string `json:"debug_id"`
			Details          []struct {
				Issue       string `json:"issue"`
				Description string `json:"description"`
			} `json:"details"`
		}
		json.Unmarshal(raw, &e)
		pe := &Error{Status: resp.StatusCode, Name: firstNonEmpty(e.Name, e.Error), Message: firstNonEmpty(e.Message, e.ErrorDescription, resp.Status),
			DebugID: firstNonEmpty(e.DebugID, resp.Header.Get("Paypal-Debug-Id"))}
		if len(e.Details) > 0 {
			pe.Issue = e.Details[0].Issue
			if e.Details[0].Description != "" {
				pe.Message = e.Details[0].Description
			}
		}
		return pe
	}
	if out != nil && len(raw) > 0 {
		return json.Unmarshal(raw, out)
	}
	return nil
}

func call(ctx context.Context, c Credentials, method, path string, body any, requestID string, out any) error {
	tok, err := accessToken(ctx, c)
	if err != nil {
		return err
	}
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base()+path, r)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if requestID != "" {
		req.Header.Set("PayPal-Request-Id", requestID) // idempotency
	}
	return do(req, out)
}

// ---------- orders ----------

// Order is the subset of an order Invoicer needs.
type Order struct {
	ID            string `json:"id"`
	Status        string `json:"status"` // CREATED, PAYER_ACTION_REQUIRED, APPROVED, COMPLETED, VOIDED
	PurchaseUnits []struct {
		CustomID string `json:"custom_id"`
		Amount   struct {
			CurrencyCode string `json:"currency_code"`
			Value        string `json:"value"`
		} `json:"amount"`
		Payments struct {
			Captures []Capture `json:"captures"`
		} `json:"payments"`
	} `json:"purchase_units"`
	Links []struct {
		Href string `json:"href"`
		Rel  string `json:"rel"`
	} `json:"links"`
	PaymentSource PaymentSource `json:"payment_source"`

	// VaultRefused is why PayPal refused to save the payment method (the
	// order was then created without saving it); nil otherwise.
	VaultRefused error `json:"-"`
}

type Capture struct {
	ID     string `json:"id"`
	Status string `json:"status"` // COMPLETED, PENDING, DECLINED…
	Amount struct {
		CurrencyCode string `json:"currency_code"`
		Value        string `json:"value"`
	} `json:"amount"`
	StatusDetails struct {
		Reason string `json:"reason"` // e.g. PENDING_REVIEW
	} `json:"status_details"`
	ProcessorResponse struct {
		AVSCode      string `json:"avs_code"`
		CVVCode      string `json:"cvv_code"`
		ResponseCode string `json:"response_code"`
	} `json:"processor_response"`
}

// Explain says, for the payments log, why a card capture was not completed:
// the status, PayPal's reason and the card network's response.
func (c *Capture) Explain() string {
	parts := []string{"capture " + c.Status}
	if c.StatusDetails.Reason != "" {
		parts = append(parts, c.StatusDetails.Reason)
	}
	if r := c.ProcessorResponse.ResponseCode; r != "" {
		if name := responseCodes[r]; name != "" {
			r += " " + name
		}
		parts = append(parts, "bank response "+r)
	}
	if v := c.ProcessorResponse.AVSCode; v != "" {
		parts = append(parts, "AVS "+v)
	}
	if v := c.ProcessorResponse.CVVCode; v != "" {
		parts = append(parts, "CVV "+v)
	}
	return strings.Join(parts, " · ")
}

// responseCodes names the most frequent card network responses
// (processor_response.response_code).
var responseCodes = map[string]string{
	"0000": "APPROVED", "00N7": "CVV2_FAILURE_POSSIBLE_RETRY_WITH_CVV", "0100": "REFERRAL", "0390": "ACCOUNT_NOT_FOUND",
	"0500": "DO_NOT_HONOR", "0580": "UNAUTHORIZED_TRANSACTION", "0880": "CRYPTOGRAPHIC_FAILURE", "0960": "SYSTEM_MALFUNCTION",
	"10BR": "ISSUER_REJECTED", "1300": "INVALID_DATA_FORMAT", "1310": "INVALID_AMOUNT", "1330": "INVALID_ACCOUNT",
	"1350": "INVALID_MERCHANT", "1380": "INVALID_EXPIRATION", "1382": "INVALID_CARD_VERIFICATION_VALUE",
	"5100": "GENERIC_DECLINE", "5110": "CVV2_FAILURE", "5120": "INSUFFICIENT_FUNDS", "5140": "CARD_CLOSED",
	"5160": "UNAUTHORIZED_USER", "5170": "AVS_FAILURE", "5180": "INVALID_OR_RESTRICTED_CARD", "5190": "SOFT_AVS",
	"5200": "DUPLICATE_TRANSACTION", "5210": "INVALID_TRANSACTION", "5400": "EXPIRED_CARD", "5650": "DECLINED_SCA_REQUIRED",
	"5700": "TRANSACTION_NOT_PERMITTED", "5710": "TX_ATTEMPTS_EXCEED_LIMIT", "5910": "ISSUER_NOT_AVAILABLE_NOT_RETRIABLE",
	"5920": "ISSUER_NOT_AVAILABLE_RETRIABLE", "7700": "ERROR_3DS", "7710": "AUTHENTICATION_FAILED", "9100": "DECLINED_PLEASE_RETRY",
	"9500": "SUSPECTED_FRAUD", "9510": "SECURITY_VIOLATION", "9520": "LOST_OR_STOLEN", "9540": "REFUSED_CARD",
	"PCNR": "CONTINGENCIES_NOT_RESOLVED", "PCVV": "CVV_FAILURE", "PPAD": "BILLING_ADDRESS", "PPAV": "ARC_AVS",
	"PPC2": "ARC_CVV", "PPCO": "COUNTRY", "PPCT": "CARD_TYPE_UNSUPPORTED", "PPCU": "CURRENCY_USED_INVALID",
	"PPD3": "SECURE_ERROR_3DS", "PPDT": "DECLINE_THRESHOLD_BREACH", "PPEX": "EXPIRY_DATE", "PPRN": "REATTEMPT_NOT_PERMITTED",
	"PPRR": "MERCHANT_NOT_REGISTERED", "PPTF": "INVALID_TRACKING_FIELDS",
}

// ApproveURL is the PayPal page where the client pays.
func (o *Order) ApproveURL() string {
	for _, l := range o.Links {
		if l.Rel == "payer-action" || l.Rel == "approve" {
			return l.Href
		}
	}
	return ""
}

// Captured returns the completed capture of the order, if any.
func (o *Order) Captured() *Capture {
	for _, u := range o.PurchaseUnits {
		for i := range u.Payments.Captures {
			if c := &u.Payments.Captures[i]; c.Status == "COMPLETED" {
				return c
			}
		}
	}
	return nil
}

// Pending tells a capture waiting for PayPal (e.g. under review).
func (o *Order) Pending() bool { return o.capture("PENDING") != nil }

// PendingCapture returns the capture waiting for PayPal, if any.
func (o *Order) PendingCapture() *Capture { return o.capture("PENDING") }

// Declined returns the capture the card's bank (or PayPal) refused, if any.
func (o *Order) Declined() *Capture {
	if c := o.capture("DECLINED"); c != nil {
		return c
	}
	return o.capture("FAILED")
}

func (o *Order) capture(status string) *Capture {
	for _, u := range o.PurchaseUnits {
		for i := range u.Payments.Captures {
			if c := &u.Payments.Captures[i]; c.Status == status {
				return c
			}
		}
	}
	return nil
}

type OrderParams struct {
	Amount      int64  // in cents
	Currency    string // EUR, USD…
	Description string
	CustomID    string // our reference, returned with the order
	BrandName   string
	Locale      string // fr-FR, en-US
	Card        bool   // open PayPal's page on the card form (no PayPal account needed)
	Inline      bool   // paid with the card fields of our own page (3-D Secure when required)
	ReturnURL   string
	CancelURL   string
	RequestID   string
	Payer       Payer // pre-fills PayPal's sign-up and card forms; optional
	Vault       bool  // save the PayPal account or card used, to charge it later
}

// Payer is what Invoicer knows of the client, sent so the client does not
// type it again on PayPal's page. Empty fields are left out.
type Payer struct {
	Email      string
	GivenName  string
	Surname    string
	Street     string // first address line
	Street2    string
	City       string
	State      string // state or province code, where the country has them (US, CA, AU)
	PostalCode string
	Country    string // ISO code; the address is only sent with one
}

func (p Payer) empty() bool { return p == Payer{} }

func (p Payer) json() map[string]any {
	out := map[string]any{}
	if p.Email != "" {
		out["email_address"] = truncate(p.Email, 254)
	}
	if p.GivenName != "" && p.Surname != "" {
		out["name"] = map[string]string{"given_name": truncate(p.GivenName, 140), "surname": truncate(p.Surname, 140)}
	}
	if p.Country != "" && (p.City != "" || p.PostalCode != "") {
		a := map[string]string{"country_code": p.Country}
		for k, v := range map[string]string{"address_line_1": truncate(p.Street, 300), "address_line_2": truncate(p.Street2, 300),
			"admin_area_2": truncate(p.City, 120), "admin_area_1": truncate(p.State, 300), "postal_code": truncate(p.PostalCode, 60)} {
			if v != "" {
				a[k] = v
			}
		}
		out["address"] = a
	}
	return out
}

// CreateOrder creates an order the client approves on PayPal's page (or, with
// Inline, in the card fields of our own page). Saving the payment method
// must be turned on in the PayPal account: when PayPal refuses it, the order
// is created without, so the client can always pay (see VaultRefused).
func CreateOrder(ctx context.Context, c Credentials, p OrderParams) (*Order, error) {
	o, err := createOrder(ctx, c, p)
	var pe *Error
	if err == nil || !p.Vault || !errors.As(err, &pe) || pe.Status >= 500 || pe.Status == http.StatusTooManyRequests {
		return o, err
	}
	p.Vault = false
	p.RequestID += "-novault"
	plain, perr := createOrder(ctx, c, p)
	if perr != nil {
		return nil, perr
	}
	plain.VaultRefused = err
	return plain, nil
}

func createOrder(ctx context.Context, c Credentials, p OrderParams) (*Order, error) {
	landing := "LOGIN"
	if p.Card {
		landing = "GUEST_CHECKOUT"
	}
	body := map[string]any{
		"intent": "CAPTURE",
		"purchase_units": []map[string]any{{
			"custom_id":   p.CustomID,
			"description": truncate(p.Description, 127),
			"amount":      map[string]string{"currency_code": strings.ToUpper(p.Currency), "value": FormatAmount(p.Amount)},
		}},
	}
	if p.Inline {
		attributes := map[string]any{"verification": map[string]string{"method": "SCA_WHEN_REQUIRED"}}
		if p.Vault {
			attributes["vault"] = map[string]string{"store_in_vault": "ON_SUCCESS"}
		}
		body["payment_source"] = map[string]any{"card": map[string]any{
			"attributes":         attributes,
			"experience_context": map[string]string{"return_url": p.ReturnURL, "cancel_url": p.CancelURL},
		}}
		var o Order
		if err := call(ctx, c, http.MethodPost, "/v2/checkout/orders", body, p.RequestID, &o); err != nil {
			return nil, err
		}
		return &o, nil
	}
	source := p.Payer.json()
	source["experience_context"] = map[string]string{
		"brand_name":          truncate(p.BrandName, 127),
		"locale":              p.Locale,
		"landing_page":        landing,
		"user_action":         "PAY_NOW",
		"shipping_preference": "NO_SHIPPING",
		"return_url":          p.ReturnURL,
		"cancel_url":          p.CancelURL,
	}
	if p.Vault {
		// several tokens per payer: the same PayPal account may pay for two
		// clients, and each keeps its own
		source["attributes"] = map[string]any{"vault": map[string]any{
			"store_in_vault": "ON_SUCCESS", "usage_type": "MERCHANT", "permit_multiple_payment_tokens": true}}
	}
	body["payment_source"] = map[string]any{"paypal": source}
	var o Order
	err := call(ctx, c, http.MethodPost, "/v2/checkout/orders", body, p.RequestID, &o)
	var pe *Error
	if err != nil && !p.Payer.empty() && errors.As(err, &pe) && (pe.Status == http.StatusBadRequest || pe.Status == http.StatusUnprocessableEntity) {
		// the client's details are only a convenience: never let a badly
		// written address stop the payment
		if p.Payer.Country != "" {
			p.Payer.Street, p.Payer.Street2, p.Payer.City, p.Payer.State, p.Payer.PostalCode, p.Payer.Country = "", "", "", "", "", ""
		} else {
			p.Payer = Payer{}
		}
		p.RequestID += "-retry"
		return createOrder(ctx, c, p)
	}
	if err != nil {
		return nil, err
	}
	if o.ApproveURL() == "" {
		return nil, errors.New("paypal: the order has no payment page")
	}
	return &o, nil
}

func GetOrder(ctx context.Context, c Credentials, id string) (*Order, error) {
	var o Order
	if err := call(ctx, c, http.MethodGet, "/v2/checkout/orders/"+url.PathEscape(id), nil, "", &o); err != nil {
		return nil, err
	}
	return &o, nil
}

// CaptureOrder takes the money of an approved order. Capturing twice is
// harmless: the second call returns the order as it is.
func CaptureOrder(ctx context.Context, c Credentials, id string) (*Order, error) {
	var o Order
	err := call(ctx, c, http.MethodPost, "/v2/checkout/orders/"+url.PathEscape(id)+"/capture", map[string]any{}, "capture-"+id, &o)
	if HasIssue(err, "ORDER_ALREADY_CAPTURED") {
		return GetOrder(ctx, c, id)
	}
	if err != nil {
		return nil, err
	}
	return &o, nil
}

// FormatAmount writes cents as PayPal expects ("123.45").
func FormatAmount(cents int64) string {
	return strconv.FormatInt(cents/100, 10) + "." + fmt.Sprintf("%02d", cents%100)
}

// ParseAmount reads "123.45" (or "123") as cents.
func ParseAmount(v string) (int64, error) {
	whole, frac, _ := strings.Cut(strings.TrimSpace(v), ".")
	if len(frac) > 2 {
		return 0, fmt.Errorf("paypal: bad amount %q", v)
	}
	frac = (frac + "00")[:2]
	w, err1 := strconv.ParseInt(whole, 10, 64)
	f, err2 := strconv.ParseInt(frac, 10, 64)
	if err1 != nil || err2 != nil || w < 0 {
		return 0, fmt.Errorf("paypal: bad amount %q", v)
	}
	return w*100 + f, nil
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

// ---------- environment detection ----------

// Detect finds whether the credentials belong to a live or a sandbox app.
func Detect(ctx context.Context, clientID, secret string) (Credentials, error) {
	live := Credentials{ClientID: clientID, Secret: secret}
	errLive := Verify(ctx, live)
	if errLive == nil {
		return live, nil
	}
	sandbox := Credentials{ClientID: clientID, Secret: secret, Sandbox: true}
	if Verify(ctx, sandbox) == nil {
		return sandbox, nil
	}
	return live, errLive
}

// ---------- webhooks ----------

// WebhookEvents are the events Invoicer listens to.
var WebhookEvents = []string{"CHECKOUT.ORDER.APPROVED", "PAYMENT.CAPTURE.COMPLETED", EventTokenCreated, EventTokenDeleted}

// Payment methods saved (it may take a moment after the payment) or removed,
// e.g. by the client in their PayPal account.
const (
	EventTokenCreated = "VAULT.PAYMENT-TOKEN.CREATED"
	EventTokenDeleted = "VAULT.PAYMENT-TOKEN.DELETED"
)

type Webhook struct {
	ID  string `json:"id"`
	URL string `json:"url"`
}

// CreateWebhook registers our endpoint on the app (reusing one already
// registered for that URL) and returns its id.
func CreateWebhook(ctx context.Context, c Credentials, endpoint string) (string, error) {
	var w Webhook
	err := call(ctx, c, http.MethodPost, "/v1/notifications/webhooks", map[string]any{"url": endpoint, "event_types": eventTypes()}, "", &w)
	if HasIssue(err, "WEBHOOK_URL_ALREADY_EXISTS") || isName(err, "WEBHOOK_URL_ALREADY_EXISTS") {
		hooks, lerr := ListWebhooks(ctx, c)
		if lerr != nil {
			return "", err
		}
		for _, h := range hooks {
			if h.URL == endpoint {
				return h.ID, nil
			}
		}
	}
	if err != nil {
		return "", err
	}
	return w.ID, nil
}

func eventTypes() []map[string]string {
	var types []map[string]string
	for _, e := range WebhookEvents {
		types = append(types, map[string]string{"name": e})
	}
	return types
}

// UpdateWebhookEvents subscribes an endpoint made by an earlier version to
// every event of WebhookEvents.
func UpdateWebhookEvents(ctx context.Context, c Credentials, id string) error {
	return call(ctx, c, http.MethodPatch, "/v1/notifications/webhooks/"+url.PathEscape(id),
		[]map[string]any{{"op": "replace", "path": "/event_types", "value": eventTypes()}}, "", nil)
}

func isName(err error, name string) bool {
	var pe *Error
	return errors.As(err, &pe) && pe.Name == name
}

func ListWebhooks(ctx context.Context, c Credentials) ([]Webhook, error) {
	var out struct {
		Webhooks []Webhook `json:"webhooks"`
	}
	if err := call(ctx, c, http.MethodGet, "/v1/notifications/webhooks", nil, "", &out); err != nil {
		return nil, err
	}
	return out.Webhooks, nil
}

// DeleteWebhook removes an endpoint; one already gone is not an error.
func DeleteWebhook(ctx context.Context, c Credentials, id string) error {
	if id == "" {
		return nil
	}
	err := call(ctx, c, http.MethodDelete, "/v1/notifications/webhooks/"+url.PathEscape(id), nil, "", nil)
	var pe *Error
	if errors.As(err, &pe) && pe.Status == http.StatusNotFound {
		return nil
	}
	return err
}

// VerifyWebhook asks PayPal whether a received event really comes from it.
func VerifyWebhook(ctx context.Context, c Credentials, webhookID string, h http.Header, body []byte) error {
	if webhookID == "" {
		return errors.New("no webhook registered")
	}
	req := map[string]any{
		"auth_algo":         h.Get("Paypal-Auth-Algo"),
		"cert_url":          h.Get("Paypal-Cert-Url"),
		"transmission_id":   h.Get("Paypal-Transmission-Id"),
		"transmission_sig":  h.Get("Paypal-Transmission-Sig"),
		"transmission_time": h.Get("Paypal-Transmission-Time"),
		"webhook_id":        webhookID,
		"webhook_event":     json.RawMessage(body),
	}
	var out struct {
		Status string `json:"verification_status"`
	}
	if err := call(ctx, c, http.MethodPost, "/v1/notifications/verify-webhook-signature", req, "", &out); err != nil {
		return err
	}
	if out.Status != "SUCCESS" {
		return errors.New("paypal: webhook signature not verified")
	}
	return nil
}

// Event is the subset of a webhook event we need.
type Event struct {
	ID        string `json:"id"`
	EventType string `json:"event_type"`
	Resource  struct {
		ID                string `json:"id"`
		SupplementaryData struct {
			RelatedIDs struct {
				OrderID string `json:"order_id"`
			} `json:"related_ids"`
		} `json:"supplementary_data"`
		// saved payment methods (VAULT.PAYMENT-TOKEN.*): ID is the token
		Metadata struct {
			OrderID string `json:"order_id"`
		} `json:"metadata"`
		PaymentSource PaymentSource `json:"payment_source"`
	} `json:"resource"`
}

// OrderID returns the order an event is about.
func (e *Event) OrderID() string {
	switch e.EventType {
	case "CHECKOUT.ORDER.APPROVED":
		return e.Resource.ID
	case EventTokenCreated, EventTokenDeleted:
		return e.Resource.Metadata.OrderID
	}
	return e.Resource.SupplementaryData.RelatedIDs.OrderID
}

// ---------- tracking ----------

// MarkDelivered adds tracking information to a capture: delivered, without
// tracking number, without notifying the buyer (an invoice for a service or
// goods already handed over). PayPal then releases the funds without asking
// the seller for proof of shipment.
// ErrAlreadyTracked tells a capture that already carries a real tracking
// number (added on PayPal by the seller): nothing more to send.
var ErrAlreadyTracked = errors.New("paypal: the payment already has a tracking number")

func MarkDelivered(ctx context.Context, c Credentials, captureID string) error {
	// exactly PayPal's documented "without tracking number" request: no
	// carrier, no tracking number
	body := map[string]any{"trackers": []map[string]any{{
		"transaction_id": captureID,
		"status":         "DELIVERED",
		"notify_buyer":   false,
	}}}
	var out struct {
		Errors []struct {
			Name    string `json:"name"`
			Message string `json:"message"`
			Details []struct {
				Issue string `json:"issue"`
			} `json:"details"`
		} `json:"errors"`
	}
	// no PayPal-Request-Id: PayPal would answer every retry with the first
	// (failed) response
	if err := call(ctx, c, http.MethodPost, "/v1/shipping/trackers-batch", body, "", &out); err != nil {
		return err
	}
	for _, e := range out.Errors {
		if strings.Contains(e.Name, "ALREADY_EXISTS") || strings.Contains(e.Message, "already exists") {
			continue // marked before
		}
		pe := &Error{Status: 200, Name: e.Name, Message: e.Message}
		if len(e.Details) > 0 {
			pe.Issue = e.Details[0].Issue
		}
		if pe.Issue == "INVALID_TRACKING_NUMBER" && strings.Contains(strings.ToLower(e.Message), "after a valid tracking number") {
			// "Empty tracking number added after a valid tracking number":
			// the seller entered the real one on PayPal, which is better
			return ErrAlreadyTracked
		}
		return pe
	}
	return nil
}
