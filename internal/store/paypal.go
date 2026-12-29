package store

// PayPalOrder is an order created for an invoice's PayPal payment page.
type PayPalOrder struct {
	ID        string
	CompanyID int64
	InvoiceID int64
	Amount    int64
	Currency  string
	Status    string // created, complete, failed
	CreatedAt int64
	Vault     string // saving of the payment method: one of the Vault… values
}

const (
	VaultAsked = "asked" // PayPal was asked to save the method; its token is awaited
	VaultDone  = "done"
	VaultNone  = "none"  // PayPal did not save it
	VaultGuest = "guest" // wanted, but a card typed on PayPal's page cannot be saved
)

func (s *Store) SavePayPalOrder(o PayPalOrder) error {
	_, err := s.DB.Exec(`INSERT INTO paypal_orders(id, company_id, invoice_id, amount, currency, status, created_at, vault) VALUES(?,?,?,?,?,'created',?,?)`,
		o.ID, o.CompanyID, o.InvoiceID, o.Amount, o.Currency, now(), o.Vault)
	return err
}

func (s *Store) PayPalOrder(id string) (*PayPalOrder, error) {
	var o PayPalOrder
	err := s.DB.QueryRow(`SELECT id, company_id, invoice_id, amount, currency, status, created_at, vault FROM paypal_orders WHERE id = ?`, id).
		Scan(&o.ID, &o.CompanyID, &o.InvoiceID, &o.Amount, &o.Currency, &o.Status, &o.CreatedAt, &o.Vault)
	if err != nil {
		return nil, notFound(err)
	}
	return &o, nil
}

func (s *Store) SetPayPalOrderStatus(id, status string) {
	s.DB.Exec(`UPDATE paypal_orders SET status = ? WHERE id = ?`, status, id)
}

func (s *Store) SetPayPalVault(id, vault string) {
	s.DB.Exec(`UPDATE paypal_orders SET vault = ? WHERE id = ?`, vault, id)
}

// AwaitedPayPalMethods lists recent paid orders whose payment method PayPal
// was still saving when they were paid.
func (s *Store) AwaitedPayPalMethods() ([]PayPalOrder, error) {
	rows, err := s.DB.Query(`SELECT id, company_id, invoice_id FROM paypal_orders WHERE status = 'complete' AND vault = 'asked' AND created_at > ?`,
		now()-3*86400)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PayPalOrder
	for rows.Next() {
		o := PayPalOrder{Status: "complete", Vault: VaultAsked}
		if err := rows.Scan(&o.ID, &o.CompanyID, &o.InvoiceID); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// OpenPayPalOrders lists recent orders that may still be paid (followed up
// when the client did not come back from PayPal).
func (s *Store) OpenPayPalOrders() ([]PayPalOrder, error) {
	rows, err := s.DB.Query(`SELECT o.id, o.company_id, o.invoice_id, o.amount, o.currency, o.status, o.created_at FROM paypal_orders o
		JOIN invoices i ON i.id = o.invoice_id WHERE o.status = 'created' AND o.created_at > ? AND i.status = 'open'`, now()-3*86400)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PayPalOrder
	for rows.Next() {
		var o PayPalOrder
		if err := rows.Scan(&o.ID, &o.CompanyID, &o.InvoiceID, &o.Amount, &o.Currency, &o.Status, &o.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// SetPayPalCapture records the capture of a paid order.
func (s *Store) SetPayPalCapture(id, captureID string) {
	s.DB.Exec(`UPDATE paypal_orders SET status = 'complete', capture_id = ? WHERE id = ?`, captureID, id)
}

func (s *Store) SetPayPalTracked(id string) {
	s.DB.Exec(`UPDATE paypal_orders SET tracked = 1 WHERE id = ?`, id)
}

// UntrackedPayPalCaptures lists recent paid orders not yet marked delivered
// on PayPal (order id → capture id).
func (s *Store) UntrackedPayPalCaptures() ([]PayPalOrder, map[string]string, error) {
	rows, err := s.DB.Query(`SELECT id, company_id, invoice_id, amount, currency, status, created_at, capture_id FROM paypal_orders
		WHERE status = 'complete' AND tracked = 0 AND capture_id != '' AND created_at > ?`, now()-60*86400)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var out []PayPalOrder
	caps := map[string]string{}
	for rows.Next() {
		var o PayPalOrder
		var c string
		if err := rows.Scan(&o.ID, &o.CompanyID, &o.InvoiceID, &o.Amount, &o.Currency, &o.Status, &o.CreatedAt, &c); err != nil {
			return nil, nil, err
		}
		out = append(out, o)
		caps[o.ID] = c
	}
	return out, caps, rows.Err()
}

// UntrackedPayPalPayments lists the paid orders of an invoice not yet marked
// delivered on PayPal, keyed like their payment ("paypal:" + order id).
func (s *Store) UntrackedPayPalPayments(invoiceID int64) map[string]string {
	out := map[string]string{}
	rows, err := s.DB.Query(`SELECT id, capture_id FROM paypal_orders WHERE invoice_id = ? AND status = 'complete' AND tracked = 0 AND capture_id != ''`, invoiceID)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id, c string
		if rows.Scan(&id, &c) == nil {
			out["paypal:"+id] = c
		}
	}
	return out
}
