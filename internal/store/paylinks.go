package store

import (
	"context"
	"database/sql"
	"strings"
)

// PaymentLink is a reusable public page: whoever opens it fills in their own
// details, gets an invoice made of the link's lines and pays it with one of
// the methods the link offers.
type PaymentLink struct {
	ID            int64
	CompanyID     int64
	Name          string
	Token         string
	Currency      string
	Lang          string // language of the page and invoices; "" = the company's
	DueDays       int
	Notes         string
	BankAccountID int64
	CardPayment   bool
	PayPalPayment bool
	Active        bool
	CreatedAt     int64

	Lines []Line
	// computed by PaymentLinks
	Uses int // invoices made from the link
	Paid int // of which paid
}

// Amount returns the total (incl. tax) of one invoice made from the link.
func (l *PaymentLink) Amount() int64 {
	lines := append([]Line(nil), l.Lines...)
	_, _, t := ComputeTotals(lines)
	return t
}

const linkCols = `id, company_id, name, token, currency, lang, due_days, notes, bank_account_id, card_payment, paypal_payment, active, created_at`

func scanLink(row interface{ Scan(...any) error }) (*PaymentLink, error) {
	l := &PaymentLink{}
	if err := row.Scan(&l.ID, &l.CompanyID, &l.Name, &l.Token, &l.Currency, &l.Lang, &l.DueDays, &l.Notes, &l.BankAccountID,
		&l.CardPayment, &l.PayPalPayment, &l.Active, &l.CreatedAt); err != nil {
		return nil, notFound(err)
	}
	return l, nil
}

func (s *Store) linkLines(l *PaymentLink) error {
	rows, err := s.DB.Query(`SELECT id, position, description, quantity, unit_price, tax_bp FROM payment_link_lines
		WHERE link_id = ? ORDER BY position`, l.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	l.Lines = nil
	for rows.Next() {
		var ln Line
		if err := rows.Scan(&ln.ID, &ln.Position, &ln.Description, &ln.Quantity, &ln.UnitPrice, &ln.TaxBP); err != nil {
			return err
		}
		l.Lines = append(l.Lines, ln)
	}
	return rows.Err()
}

func (s *Store) PaymentLinks(companyID int64) ([]*PaymentLink, error) {
	rows, err := s.DB.Query(`SELECT `+linkCols+`,
		(SELECT COUNT(*) FROM invoices i WHERE i.payment_link_id = l.id AND i.company_id = l.company_id),
		(SELECT COUNT(*) FROM invoices i WHERE i.payment_link_id = l.id AND i.company_id = l.company_id AND i.status = 'paid')
		FROM payment_links l WHERE company_id = ? ORDER BY active DESC, id DESC`, companyID)
	if err != nil {
		return nil, err
	}
	var out []*PaymentLink
	for rows.Next() {
		l := &PaymentLink{}
		if err := rows.Scan(&l.ID, &l.CompanyID, &l.Name, &l.Token, &l.Currency, &l.Lang, &l.DueDays, &l.Notes, &l.BankAccountID,
			&l.CardPayment, &l.PayPalPayment, &l.Active, &l.CreatedAt, &l.Uses, &l.Paid); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, l)
	}
	rows.Close()
	for _, l := range out {
		if err := s.linkLines(l); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Store) PaymentLink(companyID, id int64) (*PaymentLink, error) {
	l, err := scanLink(s.DB.QueryRow(`SELECT `+linkCols+` FROM payment_links WHERE id = ? AND company_id = ?`, id, companyID))
	if err != nil {
		return nil, err
	}
	return l, s.linkLines(l)
}

// PaymentLinkByToken loads the link of a public page (active or not).
func (s *Store) PaymentLinkByToken(token string) (*PaymentLink, error) {
	if token == "" {
		return nil, ErrNotFound
	}
	l, err := scanLink(s.DB.QueryRow(`SELECT `+linkCols+` FROM payment_links WHERE token = ?`, token))
	if err != nil {
		return nil, err
	}
	return l, s.linkLines(l)
}

func (s *Store) SavePaymentLink(l *PaymentLink) error {
	return withTx(context.Background(), s.DB, func(tx *sql.Tx) error {
		if l.ID == 0 {
			res, err := tx.Exec(`INSERT INTO payment_links(company_id, name, token, currency, lang, due_days, notes, bank_account_id,
				card_payment, paypal_payment, active, created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, l.CompanyID, l.Name, l.Token, l.Currency,
				l.Lang, l.DueDays, l.Notes, l.BankAccountID, b2i(l.CardPayment), b2i(l.PayPalPayment), b2i(l.Active), now())
			if err != nil {
				return err
			}
			l.ID, _ = res.LastInsertId()
		} else if _, err := tx.Exec(`UPDATE payment_links SET name=?, currency=?, lang=?, due_days=?, notes=?, bank_account_id=?,
			card_payment=?, paypal_payment=?, active=? WHERE id=? AND company_id=?`, l.Name, l.Currency, l.Lang, l.DueDays, l.Notes,
			l.BankAccountID, b2i(l.CardPayment), b2i(l.PayPalPayment), b2i(l.Active), l.ID, l.CompanyID); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM payment_link_lines WHERE link_id = ?`, l.ID); err != nil {
			return err
		}
		for i, ln := range l.Lines {
			if _, err := tx.Exec(`INSERT INTO payment_link_lines(link_id, position, description, quantity, unit_price, tax_bp)
				VALUES(?,?,?,?,?,?)`, l.ID, i, ln.Description, ln.Quantity, ln.UnitPrice, ln.TaxBP); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) SetPaymentLinkActive(companyID, id int64, active bool) error {
	_, err := s.DB.Exec(`UPDATE payment_links SET active = ? WHERE id = ? AND company_id = ?`, b2i(active), id, companyID)
	return err
}

// DeletePaymentLink removes a link; its invoices stay.
func (s *Store) DeletePaymentLink(companyID, id int64) error {
	return withTx(context.Background(), s.DB, func(tx *sql.Tx) error {
		res, err := tx.Exec(`DELETE FROM payment_links WHERE id = ? AND company_id = ?`, id, companyID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		_, err = tx.Exec(`UPDATE invoices SET payment_link_id = 0 WHERE payment_link_id = ? AND company_id = ?`, id, companyID)
		return err
	})
}

// SetInvoicePaymentLink records the link an invoice was made from.
func (s *Store) SetInvoicePaymentLink(companyID, invoiceID, linkID int64) error {
	_, err := s.DB.Exec(`UPDATE invoices SET payment_link_id = ? WHERE id = ? AND company_id = ?`, linkID, invoiceID, companyID)
	return err
}

// InvoicePaymentLink returns the link an invoice was made from (nil if none).
func (s *Store) InvoicePaymentLink(companyID, invoiceID int64) *PaymentLink {
	l, err := scanLink(s.DB.QueryRow(`SELECT `+linkCols+` FROM payment_links WHERE company_id = ?
		AND id = (SELECT payment_link_id FROM invoices WHERE id = ? AND company_id = ?)`, companyID, invoiceID, companyID))
	if err != nil {
		return nil
	}
	return l
}

func (s *Store) PaymentLinkInvoices(companyID, linkID int64) ([]*Invoice, error) {
	rows, err := s.DB.Query(`SELECT `+invoiceCols+` FROM invoices i JOIN clients c ON c.id = i.client_id
		WHERE i.company_id = ? AND i.payment_link_id = ? ORDER BY i.id DESC LIMIT 50`, companyID, linkID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Invoice
	for rows.Next() {
		inv, err := scanInvoice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, inv)
	}
	return out, rows.Err()
}

// AbandonedLinkInvoices returns invoices made from a payment link, to be paid
// online only (no bank transfer offered), nothing paid, created before
// `before` (unix time): the payer left without paying.
func (s *Store) AbandonedLinkInvoices(before int64) ([]*Invoice, error) {
	rows, err := s.DB.Query(`SELECT `+invoiceCols+` FROM invoices i JOIN clients c ON c.id = i.client_id
		WHERE i.payment_link_id != 0 AND i.status = 'open' AND i.amount_paid = 0 AND i.bank_account_id = ? AND i.created_at < ?
		ORDER BY i.id LIMIT 200`, BankNone, before)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Invoice
	for rows.Next() {
		inv, err := scanInvoice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, inv)
	}
	return out, rows.Err()
}

// LinkClient returns the client of the company with exactly these details
// (a returning payer), or nil: a payer never changes an existing client.
func (s *Store) LinkClient(companyID int64, name, email, address, taxID string) *Client {
	norm := func(v string) string { return strings.ToLower(strings.Join(strings.Fields(v), " ")) }
	rows, err := s.DB.Query(`SELECT `+clientCols+` FROM clients WHERE company_id = ? AND archived = 0 AND shared = 0
		AND LOWER(email) = LOWER(?) ORDER BY id DESC LIMIT 20`, companyID, strings.TrimSpace(email))
	if err != nil {
		return nil
	}
	defer rows.Close()
	for rows.Next() {
		c, err := scanClient(rows)
		if err != nil {
			return nil
		}
		if norm(c.Name) == norm(name) && norm(c.Address) == norm(address) && norm(c.TaxID) == norm(taxID) {
			return c
		}
	}
	return nil
}
