package web

import (
	"strconv"

	"github.com/flocom/invoicer/internal/i18n"
	"github.com/flocom/invoicer/internal/money"
	"github.com/flocom/invoicer/internal/security"
	"github.com/flocom/invoicer/internal/store"
)

type payLinkFormData struct {
	L        *store.PaymentLink
	Banks    []*store.BankAccount
	IsNew    bool
	URL      string
	Methods  []string // what the page offers now
	Invoices []*store.Invoice
}

func (s *Server) payLinkList(c *Ctx) error {
	list, err := s.Store.PaymentLinks(c.Company.ID)
	if err != nil {
		return err
	}
	return s.render(c, 200, "paylinks", s.page(c, c.t("nav.paylinks"), "paylinks", list))
}

func (s *Server) payLinkURL(l *store.PaymentLink) string { return s.App.BaseURL() + "/l/" + l.Token }

func (s *Server) payLinkForm(c *Ctx) error {
	co := c.Company
	d := &payLinkFormData{}
	d.Banks, _ = s.Store.BankAccounts(co.ID)
	if id := c.id("id"); id != 0 {
		l, err := s.Store.PaymentLink(co.ID, id)
		if err != nil {
			return err
		}
		d.L, d.URL, d.Methods = l, s.payLinkURL(l), s.App.LinkMethods(co, l)
		d.Invoices, _ = s.Store.PaymentLinkInvoices(co.ID, l.ID)
	} else {
		d.IsNew = true
		d.L = &store.PaymentLink{Currency: co.DefaultCurrency, DueDays: 0, Notes: co.DefaultNotes, Active: true,
			CardPayment: co.HasStripe(), PayPalPayment: co.HasPayPal(), Lines: []store.Line{{Quantity: 1000, TaxBP: co.DefaultTaxBP}}}
	}
	title := c.t("paylink.new")
	if !d.IsNew {
		title = d.L.Name
	}
	return s.render(c, 200, "paylink_form", s.page(c, title, "paylinks", d))
}

func (s *Server) payLinkSave(c *Ctx) error {
	co := c.Company
	l := &store.PaymentLink{CompanyID: co.ID, Active: true, Token: security.Token(16)}
	isNew := true
	if id := c.id("id"); id != 0 {
		var err error
		if l, err = s.Store.PaymentLink(co.ID, id); err != nil {
			return err
		}
		isNew = false
	}
	l.Name = clip(c.form("name"), 200)
	l.Currency = c.form("currency")
	l.DueDays, _ = strconv.Atoi(c.form("due_days"))
	l.Notes = clip(c.form("notes"), 4000)
	l.Lang = ""
	if v := c.form("lang"); i18n.Valid(v) {
		l.Lang = v
	}
	l.BankAccountID = s.bankChoice(c)
	l.CardPayment = c.form("card_payment") == "1"
	l.PayPalPayment = c.form("paypal_payment") == "1"
	lines, lerr := parseLines(c)
	if lines != nil {
		l.Lines = lines
	}
	fail := func(key string) error {
		if len(l.Lines) == 0 {
			l.Lines = []store.Line{{Quantity: 1000, TaxBP: co.DefaultTaxBP}}
		}
		d := &payLinkFormData{L: l, IsNew: isNew}
		d.Banks, _ = s.Store.BankAccounts(co.ID)
		p := s.page(c, c.t("paylink.new"), "paylinks", d)
		p.Error = c.t(key)
		return s.render(c, 400, "paylink_form", p)
	}
	if l.Name == "" {
		return fail("err.name_required")
	}
	if !money.ValidCurrency(l.Currency) {
		return fail("err.currency")
	}
	if l.DueDays < 0 || l.DueDays > 365 {
		return fail("err.dates")
	}
	if lerr != nil {
		return fail(lerr.Error())
	}
	if len(l.Lines) == 0 {
		return fail("err.lines")
	}
	if l.Amount() <= 0 {
		return fail("paylink.err_amount")
	}
	if len(s.App.LinkMethods(co, l)) == 0 {
		return fail("paylink.err_methods")
	}
	if err := s.Store.SavePaymentLink(l); err != nil {
		return err
	}
	if isNew {
		c.audit("paylink.created", l.Name)
	} else {
		c.audit("paylink.updated", l.Name)
	}
	c.ok("paylink.saved")
	return c.redirect(c.cpath("/payment-links/%d", l.ID))
}

func (s *Server) payLinkToggle(c *Ctx) error {
	l, err := s.Store.PaymentLink(c.Company.ID, c.id("id"))
	if err != nil {
		return err
	}
	if err := s.Store.SetPaymentLinkActive(c.Company.ID, l.ID, !l.Active); err != nil {
		return err
	}
	c.audit("paylink.toggle", l.Name)
	if l.Active {
		c.ok("paylink.disabled")
	} else {
		c.ok("paylink.enabled")
	}
	return c.redirect(c.cpath("/payment-links/%d", l.ID))
}

func (s *Server) payLinkDelete(c *Ctx) error {
	l, err := s.Store.PaymentLink(c.Company.ID, c.id("id"))
	if err != nil {
		return err
	}
	if err := s.Store.DeletePaymentLink(c.Company.ID, l.ID); err != nil {
		return err
	}
	c.audit("paylink.deleted", l.Name)
	c.ok("paylink.deleted")
	return c.redirect(c.cpath("/payment-links"))
}
