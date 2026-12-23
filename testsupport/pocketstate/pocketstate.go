// Package pocketstate reads and edits a cashctl wallet's sealed bills for
// tests that run the real binary: they need a bill's stored secret, or a wrong
// one, and the store is encrypted to the wallet's own key.
package pocketstate

import (
	"context"
	"fmt"

	"github.com/ohstr/cashctl/internal/ledger"
	"github.com/ohstr/cashctl/internal/pocket"
)

func withEntry(dir, privHex, id string, use func(*pocket.LedgerStore, *ledger.Entry) error) error {
	s, err := pocket.OpenLedgerStore(context.Background(), dir, privHex, ledger.LokiHRP)
	if err != nil {
		return err
	}
	defer func() { _ = s.Close() }()
	e, ok := s.Find(id)
	if !ok {
		return fmt.Errorf("pocketstate: no bill %s in %s", id, dir)
	}
	return use(s, e)
}

// CashSecret is the cash secret stored with bill id in the wallet at dir.
func CashSecret(dir, privHex, id string) (secret string, err error) {
	err = withEntry(dir, privHex, id, func(_ *pocket.LedgerStore, e *ledger.Entry) error {
		secret = e.CashSecret
		return nil
	})
	return secret, err
}

// SetCashSecret replaces the cash secret stored with bill id.
func SetCashSecret(dir, privHex, id, secret string) error {
	return withEntry(dir, privHex, id, func(s *pocket.LedgerStore, e *ledger.Entry) error {
		e.CashSecret = secret
		return s.Save()
	})
}
