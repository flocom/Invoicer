package paypal

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Saved payment methods ("vault"): the PayPal account or the card used to pay
// an order is saved by PayPal, which gives a token to charge it later without
// the client. Card numbers never reach Invoicer.

// PaymentSource is what PayPal tells about how an order was paid.
type PaymentSource struct {
	PayPal *struct {
		Email      string     `json:"email_address"`
		Attributes attributes `json:"attributes"`
	} `json:"paypal"`
	Card *struct {
		Brand      string     `json:"brand"`
		LastDigits string     `json:"last_digits"`
		Expiry     string     `json:"expiry"` // 2027-02
		Attributes attributes `json:"attributes"`
	} `json:"card"`
}

type attributes struct {
	Vault *struct {
		ID     string `json:"id"`
		Status string `json:"status"` // VAULTED, or APPROVED: saved in a moment, without id yet
	} `json:"vault"`
}

// SavedMethod is a payment method saved by PayPal.
type SavedMethod struct {
	ID       string // token to charge; empty while PayPal is still saving it
	Wallet   bool   // a PayPal account, otherwise a card
	Email    string // of the PayPal account
	Brand    string // visa, mastercard…
	Last4    string
	ExpMonth int
	ExpYear  int
}

func (s PaymentSource) method() (*SavedMethod, attributes) {
	switch {
	case s.PayPal != nil:
		return &SavedMethod{Wallet: true, Email: s.PayPal.Email}, s.PayPal.Attributes
	case s.Card != nil:
		m := &SavedMethod{Brand: strings.ToLower(s.Card.Brand), Last4: s.Card.LastDigits}
		if len(m.Last4) > 4 {
			m.Last4 = m.Last4[len(m.Last4)-4:]
		}
		if y, mo, ok := strings.Cut(s.Card.Expiry, "-"); ok {
			m.ExpYear, _ = strconv.Atoi(y)
			m.ExpMonth, _ = strconv.Atoi(mo)
		}
		return m, s.Card.Attributes
	}
	return nil, attributes{}
}

// Saved returns the payment method saved with the order; nil when PayPal
// did not save any.
func (o *Order) Saved() *SavedMethod {
	m, a := o.PaymentSource.method()
	if m == nil || a.Vault == nil {
		return nil
	}
	m.ID = a.Vault.ID
	return m
}

// Saved returns the payment method an EventTokenCreated event is about.
func (e *Event) Saved() *SavedMethod {
	m, _ := e.Resource.PaymentSource.method()
	if m != nil {
		m.ID = e.Resource.ID
	}
	return m
}

type ChargeParams struct {
	Amount      int64 // in cents
	Currency    string
	Description string
	CustomID    string
	Token       string // SavedMethod.ID
	Wallet      bool
	Recurring   bool   // part of a schedule the client agreed to
	RequestID   string // the same id never charges twice (PayPal remembers it for 6 hours)
}

// ChargeSaved charges a saved payment method without the client: the order is
// created and captured in one step.
func ChargeSaved(ctx context.Context, c Credentials, p ChargeParams) (*Order, error) {
	kind, credential := "card", map[string]string{"payment_initiator": "MERCHANT", "payment_type": "UNSCHEDULED", "usage": "SUBSEQUENT"}
	if p.Recurring {
		credential["payment_type"] = "RECURRING"
	}
	if p.Wallet {
		kind = "paypal"
		delete(credential, "payment_type") // cards only
	}
	var o Order
	err := call(ctx, c, http.MethodPost, "/v2/checkout/orders", map[string]any{
		"intent": "CAPTURE",
		"purchase_units": []map[string]any{{
			"custom_id":   p.CustomID,
			"description": truncate(p.Description, 127),
			"amount":      map[string]string{"currency_code": strings.ToUpper(p.Currency), "value": FormatAmount(p.Amount)},
		}},
		"payment_source": map[string]any{kind: map[string]any{"vault_id": p.Token, "stored_credential": credential}},
	}, p.RequestID, &o)
	if err != nil {
		return nil, err
	}
	if o.ID == "" {
		return nil, errors.New("paypal: no order in the answer")
	}
	return &o, nil
}

// Refused tells an error by which PayPal clearly did not take the money.
// After any other one (no answer, PayPal's own failure) the outcome is
// unknown: ask again with the same request id.
func Refused(err error) bool {
	var pe *Error
	return errors.As(err, &pe) && pe.Status >= 400 && pe.Status < 500 && pe.Status != http.StatusRequestTimeout &&
		pe.Status != http.StatusConflict && pe.Status != http.StatusTooManyRequests && pe.Issue != "PREVIOUS_REQUEST_IN_PROGRESS"
}

// DeleteSaved makes PayPal forget a saved payment method; one already gone is
// not an error.
func DeleteSaved(ctx context.Context, c Credentials, token string) error {
	err := call(ctx, c, http.MethodDelete, "/v3/vault/payment-tokens/"+url.PathEscape(token), nil, "", nil)
	var pe *Error
	if errors.As(err, &pe) && pe.Status == http.StatusNotFound {
		return nil
	}
	return err
}
