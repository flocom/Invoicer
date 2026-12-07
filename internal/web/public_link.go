package web

import (
	"context"
	"log/slog"
	"net/http"
	"net/mail"
	"time"

	"github.com/flocom/invoicer/internal/app"
	"github.com/flocom/invoicer/internal/store"
)

// Payment link pages are public: whoever has the link fills in their own
// details, gets an invoice in their name and pays it.

type linkPage struct {
	L       *store.PaymentLink
	Co      *store.Company
	HasLogo bool
	Methods []string
	Payer   app.Payer
	Lines   []store.Line
	Sub     int64
	Tax     int64
	Total   int64
	Groups  []store.TaxGroup
}

func (s *Server) loadLink(c *Ctx) (*store.PaymentLink, *store.Company, error) {
	if !s.limiter.allow("public:"+c.RL, 60, time.Minute) {
		return nil, nil, store.ErrNotFound
	}
	l, err := s.Store.PaymentLinkByToken(c.R.PathValue("token"))
	if err != nil {
		return nil, nil, err
	}
	co, err := s.Store.Company(l.CompanyID)
	if err != nil || co.Archived {
		return nil, nil, store.ErrNotFound
	}
	c.Lang = app.LinkLang(co, l)
	c.User, c.Company = nil, nil
	return l, co, nil
}

func (s *Server) renderLink(c *Ctx, status int, l *store.PaymentLink, co *store.Company, p app.Payer, errKey string) error {
	lines := append([]store.Line(nil), l.Lines...)
	sub, tax, total := store.ComputeTotals(lines)
	d := &linkPage{L: l, Co: co, HasLogo: len(co.Logo) > 0, Methods: s.App.LinkMethods(co, l), Payer: p, Lines: lines,
		Sub: sub, Tax: tax, Total: total, Groups: store.TaxGroups(lines)}
	pg := s.page(c, l.Name, "", d)
	pg.Bare = true
	if errKey != "" {
		pg.Error = c.t(errKey)
	}
	c.W.Header().Set("X-Robots-Tag", "noindex, nofollow")
	c.W.Header().Set("Referrer-Policy", "no-referrer")
	return s.render(c, status, "public_link", pg)
}

func (s *Server) publicLink(c *Ctx) error {
	l, co, err := s.loadLink(c)
	if err != nil {
		return err
	}
	return s.renderLink(c, 200, l, co, app.Payer{}, "")
}

func (s *Server) publicLinkSubmit(c *Ctx) error {
	l, co, err := s.loadLink(c)
	if err != nil {
		return err
	}
	p := app.Payer{Name: clip(c.form("name"), 200), Contact: clip(c.form("contact_name"), 200), Email: clip(c.form("email"), 200),
		Address: clip(c.form("address"), 1000), TaxID: clip(c.form("tax_id"), 60)}
	method := c.form("method")
	if !l.Active || len(s.App.LinkMethods(co, l)) == 0 {
		return s.renderLink(c, http.StatusGone, l, co, p, "")
	}
	if p.Name == "" {
		return s.renderLink(c, 400, l, co, p, "paylink.err_name")
	}
	if a, err := mail.ParseAddress(p.Email); err != nil || a.Address != p.Email {
		return s.renderLink(c, 400, l, co, p, "paylink.err_email")
	}
	if p.Address == "" {
		return s.renderLink(c, 400, l, co, p, "paylink.err_address")
	}
	// every submission issues a numbered invoice: keep strangers from
	// filling the books
	if !s.limiter.allow("paylink:"+c.RL, 5, 10*time.Minute) || !s.limiter.allow("paylink:"+l.Token, 60, time.Hour) {
		return s.renderLink(c, http.StatusTooManyRequests, l, co, p, "err.rate_limited")
	}
	ctx, cancel := context.WithTimeout(c.R.Context(), 30*time.Second)
	defer cancel()
	inv, err := s.App.InvoiceFromLink(ctx, co, l, p, method)
	if err != nil {
		slog.Warn("payment link", "link", l.ID, "err", err)
		return s.renderLink(c, 400, l, co, p, "paylink.err_method")
	}
	to := "/i/" + inv.PublicToken
	switch method {
	case app.LinkCard:
		// the card form of the invoice page (Stripe's, or PayPal's without
		// Stripe); Stripe Checkout when Stripe has no publishable key
		if inv.CardPayable(co) && app.CardFormKey(co) == "" {
			to = "/pay/" + inv.PublicToken
		} else {
			to += "#pay-card"
		}
	case app.LinkPayPal:
		to = "/paypal/" + inv.PublicToken
	}
	http.Redirect(c.W, c.R, to, http.StatusSeeOther)
	return nil
}

// publicLinkAddress suggests addresses to the payer of an active link
// (limited per visitor and per link: the lookups may be paid, e.g. Google).
func (s *Server) publicLinkAddress(c *Ctx) error {
	l, co, err := s.loadLink(c)
	if err != nil || !l.Active {
		return c.json(404, map[string]string{"error": "not found"})
	}
	return s.addressLookup(c, []string{"addr:" + c.RL, "addr-link:" + l.Token}, []int{30, 120}, app.LinkLang(co, l))
}

func (s *Server) publicLinkAddressPlace(c *Ctx) error {
	l, co, err := s.loadLink(c)
	if err != nil || !l.Active {
		return c.json(404, map[string]string{"error": "not found"})
	}
	return s.addressResolve(c, []string{"addr:" + c.RL, "addr-link:" + l.Token}, []int{30, 120}, app.LinkLang(co, l))
}
