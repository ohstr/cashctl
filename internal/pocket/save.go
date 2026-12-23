package pocket

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/ohstr/cashctl/internal/ledger"
)

// maxLoadTries bounds how often a load that overlapped another process's save
// is read again.
const maxLoadTries = 50

// baseRow is one row as this process last read or wrote it. NIP-44 draws a new
// nonce per seal, so the ciphertext changes on every write and serves as the
// row's version: a stored blob other than sealed was written by someone else.
type baseRow[T any] struct {
	val    T
	sealed string
	// fallback marks a row sealed under the device key (written before
	// `cashctl init`); the next save re-seals it under the wallet's key.
	fallback bool
}

// baseline is what Save diffs against, so it writes only the rows this process
// changed.
type baseline struct {
	entries  map[string]baseRow[ledger.Entry]
	calls    map[string]baseRow[ledger.Call]
	handoffs map[int64]baseRow[ledger.Handoff]
	history  int
}

// newLedgerStore loads p's sealed tables as a store ready to save.
func newLedgerStore(ctx context.Context, p *Pocket) (*LedgerStore, error) {
	for range maxLoadTries {
		before, err := p.Cache.StoreVersion()
		if err != nil {
			return nil, err
		}
		l, base, err := loadLedger(p)
		if err != nil {
			return nil, err
		}
		// The tables are read one by one. Every save bumps the version, so an
		// unchanged one proves no save landed between them.
		after, err := p.Cache.StoreVersion()
		if err != nil {
			return nil, err
		}
		if before == after {
			return &LedgerStore{Ledger: l, p: p, ctx: ctx, base: base}, nil
		}
		time.Sleep(5 * time.Millisecond)
	}
	return nil, fmt.Errorf("%w (the pocket store kept changing while it was read)", ledger.ErrConcurrentUpdate)
}

// clone copies a flat record with its pointers and slices, so a change made
// through one of them still shows up as a change against the baseline.
func clone[T any](v T) T {
	rv := reflect.ValueOf(&v).Elem()
	for i := range rv.NumField() {
		f := rv.Field(i)
		if !f.CanSet() {
			continue
		}
		switch f.Kind() {
		case reflect.Pointer:
			if !f.IsNil() {
				p := reflect.New(f.Type().Elem())
				p.Elem().Set(f.Elem())
				f.Set(p)
			}
		case reflect.Slice:
			if !f.IsNil() {
				s := reflect.MakeSlice(f.Type(), f.Len(), f.Len())
				reflect.Copy(s, f)
				f.Set(s)
			}
		}
	}
	return v
}

// change is one row Save writes. adopt marks a row whose content this process
// did not touch: it is only re-sealed, and left alone if another process has
// written it since.
type change[K comparable, T any] struct {
	key    K
	row    baseRow[T]
	known  bool
	adopt  bool
	before baseRow[T]
}

// changes returns the rows of cur that differ from base, sealed.
func changes[K comparable, T any](cur []T, base map[K]baseRow[T], key func(T) K, sealRow func(T) (string, error)) ([]change[K, T], error) {
	var out []change[K, T]
	for _, v := range cur {
		k := key(v)
		b, known := base[k]
		same := known && reflect.DeepEqual(b.val, v)
		if same && !b.fallback {
			continue
		}
		blob, err := sealRow(v)
		if err != nil {
			return nil, err
		}
		out = append(out, change[K, T]{key: k, row: baseRow[T]{val: clone(v), sealed: blob}, known: known, adopt: same, before: b})
	}
	return out, nil
}

// removed returns the keys of base that cur no longer has.
func removed[K comparable, T any](cur []T, base map[K]baseRow[T], key func(T) K) []K {
	present := make(map[K]bool, len(cur))
	for _, v := range cur {
		present[key(v)] = true
	}
	var out []K
	for k := range base {
		if !present[k] {
			out = append(out, k)
		}
	}
	return out
}

// foreign opens the stored rows another process added or changed since this
// one loaded.
func foreign[K comparable, T any](disk map[K]string, base map[K]baseRow[T], openRow func(string) (T, error)) (map[K]T, error) {
	out := map[K]T{}
	for k, blob := range disk {
		if b, ok := base[k]; ok && b.sealed == blob {
			continue
		}
		v, err := openRow(blob)
		if err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, nil
}

func entryKey(e ledger.Entry) string { return e.ID }
func callKey(c ledger.Call) string   { return c.RequestID }
func handoffKey(h ledger.Handoff) int64 {
	return h.ID
}

// Save writes the rows this process changed since it loaded, in one
// transaction, so commands on different bills can run at once. A crash leaves
// the previous state whole: a spent source is never stored without its call.
//
// It writes nothing and returns
//   - ledger.ErrConcurrentUpdate when another process changed one of those rows,
//     or a bill that a new call here spends;
//   - ledger.ErrAlreadyHeld when another process has taken in the same bill.
func (s *LedgerStore) Save() error {
	priv, pub, fbPriv, fbPub := s.p.userPriv, s.p.userPub, s.p.fallbackPriv, s.p.fallbackPub

	entries, err := changes(s.Entries, s.base.entries, entryKey, func(e ledger.Entry) (string, error) { return sealEntry(e, priv, pub) })
	if err != nil {
		return err
	}
	calls, err := changes(s.Calls, s.base.calls, callKey, func(c ledger.Call) (string, error) { return sealCall(c, priv, pub) })
	if err != nil {
		return err
	}
	var known []ledger.Handoff
	for _, h := range s.Handoffs {
		if h.ID != 0 {
			known = append(known, h)
		}
	}
	handoffs, err := changes(known, s.base.handoffs, handoffKey, func(h ledger.Handoff) (string, error) { return sealHandoff(h, priv, pub) })
	if err != nil {
		return err
	}
	goneEntries := removed(s.Entries, s.base.entries, entryKey)
	goneCalls := removed(s.Calls, s.base.calls, callKey)

	now := time.Now().Unix()
	newHandoffs := map[int]baseRow[ledger.Handoff]{}

	err = s.p.Cache.saveTx(func(tx *sql.Tx) error {
		diskEntries, err := readSealed[string](tx, `SELECT id, sealed FROM entries_full`)
		if err != nil {
			return err
		}
		diskCalls, err := readSealed[string](tx, `SELECT request_id, sealed FROM pending_calls`)
		if err != nil {
			return err
		}
		theirEntries, err := foreign(diskEntries, s.base.entries, func(b string) (ledger.Entry, error) { return openEntryFB(b, priv, pub, fbPriv, fbPub) })
		if err != nil {
			return err
		}
		theirCalls, err := foreign(diskCalls, s.base.calls, func(b string) (ledger.Call, error) { return openCallFB(b, priv, pub, fbPriv, fbPub) })
		if err != nil {
			return err
		}

		var theirs ledger.Ledger
		for _, e := range theirEntries {
			theirs.Entries = append(theirs.Entries, e)
		}
		for _, c := range entries {
			if !c.known && ledger.Live(c.row.val.Status) {
				if held, ok := theirs.FindByToken(c.row.val.Token); ok && ledger.Live(held.Status) {
					return ledger.ErrAlreadyHeld
				}
			}
			stored, onDisk := diskEntries[c.key]
			write, err := mayWrite(c.known, c.adopt, onDisk, stored == c.before.sealed)
			if err != nil {
				return fmt.Errorf("%w (entry %s)", err, c.key)
			}
			// A bill taken back in reuses its old row, so the check above does
			// not cover it; a second live row for the same bill is refused here.
			if write && c.known && ledger.Live(c.row.val.Status) && !ledger.Live(c.before.val.Status) {
				if held, ok := theirs.FindByToken(c.row.val.Token); ok && ledger.Live(held.Status) {
					return ledger.ErrAlreadyHeld
				}
			}
			if !write {
				continue
			}
			if _, err := tx.Exec(`INSERT INTO entries_full(id, w, sealed, updated_at) VALUES(?,?,?,?)
				ON CONFLICT(id) DO UPDATE SET w=excluded.w, sealed=excluded.sealed, updated_at=excluded.updated_at`,
				c.key, c.row.val.WalletPubkey, c.row.sealed, now); err != nil {
				return err
			}
		}
		for _, c := range calls {
			stored, onDisk := diskCalls[c.key]
			if !c.known {
				if onDisk {
					return ledger.ErrDuplicateCall
				}
				if err := refuseSharedSource(c.row.val, theirEntries, theirCalls); err != nil {
					return err
				}
			}
			write, err := mayWrite(c.known, c.adopt, onDisk, stored == c.before.sealed)
			if err != nil {
				return fmt.Errorf("%w (call %s)", err, c.row.val.CallID)
			}
			if !write {
				continue
			}
			if _, err := tx.Exec(`INSERT INTO pending_calls(request_id, sealed, updated_at) VALUES(?,?,?)
				ON CONFLICT(request_id) DO UPDATE SET sealed=excluded.sealed, updated_at=excluded.updated_at`,
				c.key, c.row.sealed, now); err != nil {
				return err
			}
		}
		for _, id := range goneEntries {
			if stored, ok := diskEntries[id]; ok && stored != s.base.entries[id].sealed {
				return fmt.Errorf("%w (entry %s)", ledger.ErrConcurrentUpdate, id)
			}
			if _, err := tx.Exec(`DELETE FROM entries_full WHERE id = ?`, id); err != nil {
				return err
			}
		}
		for _, id := range goneCalls {
			if stored, ok := diskCalls[id]; ok && stored != s.base.calls[id].sealed {
				return fmt.Errorf("%w (call %s)", ledger.ErrConcurrentUpdate, s.base.calls[id].val.CallID)
			}
			if _, err := tx.Exec(`DELETE FROM pending_calls WHERE request_id = ?`, id); err != nil {
				return err
			}
		}
		if err := s.saveHandoffs(tx, handoffs, newHandoffs, now); err != nil {
			return err
		}
		if err := s.saveHistory(tx, now); err != nil {
			return err
		}
		return s.saveStaged(tx, now)
	})
	if err != nil {
		return err
	}

	// Only now, with the rows durable, does the baseline move.
	for _, c := range entries {
		s.base.entries[c.key] = c.row
	}
	for _, c := range calls {
		s.base.calls[c.key] = c.row
	}
	for _, c := range handoffs {
		s.base.handoffs[c.key] = c.row
	}
	for i, r := range newHandoffs {
		s.Handoffs[i].ID = r.val.ID
		s.base.handoffs[r.val.ID] = r
	}
	for _, id := range goneEntries {
		delete(s.base.entries, id)
	}
	for _, id := range goneCalls {
		delete(s.base.calls, id)
	}
	s.base.history = len(s.History)
	s.DropStagedOrders()
	s.DropStagedWithdrawals()
	return nil
}

// mayWrite decides one row's write from what the store holds now. unchanged
// says the stored row is still the one this process loaded.
func mayWrite(known, adopt, onDisk, unchanged bool) (bool, error) {
	switch {
	case !known && !onDisk, known && onDisk && unchanged:
		return true, nil
	case adopt:
		return false, nil
	default:
		return false, ledger.ErrConcurrentUpdate
	}
}

// refuseSharedSource refuses a new open call that spends a bill another process
// has changed, or has its own open call on, since this one loaded.
func refuseSharedSource(c ledger.Call, theirEntries map[string]ledger.Entry, theirCalls map[string]ledger.Call) error {
	if !c.Open() {
		return nil
	}
	for _, id := range c.SourceEntryIDs {
		if _, ok := theirEntries[id]; ok {
			return fmt.Errorf("%w (entry %s)", ledger.ErrConcurrentUpdate, id)
		}
		for _, t := range theirCalls {
			if !t.Open() {
				continue
			}
			for _, src := range t.SourceEntryIDs {
				if src == id {
					return fmt.Errorf("%w (bill %s has an open call %s from another process)", ledger.ErrConcurrentUpdate, id, t.CallID)
				}
			}
		}
	}
	return nil
}

// saveHandoffs updates known handoffs and inserts new ones, whose ids are
// picked here so two processes never share one. A known handoff only ever has
// its status refreshed, so the later refresh wins.
func (s *LedgerStore) saveHandoffs(tx *sql.Tx, changed []change[int64, ledger.Handoff], added map[int]baseRow[ledger.Handoff], now int64) error {
	for _, c := range changed {
		if c.adopt {
			var stored string
			err := tx.QueryRow(`SELECT sealed FROM handoffs WHERE id = ?`, c.key).Scan(&stored)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if stored != c.before.sealed {
				continue
			}
		}
		if _, err := tx.Exec(`INSERT INTO handoffs(id, sealed, updated_at) VALUES(?,?,?)
			ON CONFLICT(id) DO UPDATE SET sealed=excluded.sealed, updated_at=excluded.updated_at`, c.key, c.row.sealed, now); err != nil {
			return err
		}
	}
	var next int64
	if err := tx.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM handoffs`).Scan(&next); err != nil {
		return err
	}
	for i, h := range s.Handoffs {
		if h.ID != 0 {
			continue
		}
		next++
		h.ID = next
		blob, err := sealHandoff(h, s.p.userPriv, s.p.userPub)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO handoffs(id, sealed, updated_at) VALUES(?,?,?)`, h.ID, blob, now); err != nil {
			return err
		}
		added[i] = baseRow[ledger.Handoff]{val: clone(h), sealed: blob}
	}
	return nil
}

// saveHistory appends this process's new lines to the stored log, which another
// process may have added to. The log is display-only: one that can't be opened
// is started again rather than failing a save that records money.
func (s *LedgerStore) saveHistory(tx *sql.Tx, now int64) error {
	added := s.History[min(s.base.history, len(s.History)):]
	var blob string
	err := tx.QueryRow(`SELECT sealed FROM history_log WHERE id = 0`).Scan(&blob)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var log []ledger.HistoryEntry
	reseal := false
	if blob != "" {
		if h, err := openHistoryLog(blob, s.p.userPriv, s.p.userPub); err == nil {
			log = h
		} else if h, err := openHistoryLogFB(blob, s.p.userPriv, s.p.userPub, s.p.fallbackPriv, s.p.fallbackPub); err == nil {
			log, reseal = h, true
		}
	}
	if len(added) == 0 && !reseal {
		return nil
	}
	sealed, err := sealHistoryLog(append(log, added...), s.p.userPriv, s.p.userPub)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO history_log(id, sealed, updated_at) VALUES(0, ?, ?)
		ON CONFLICT(id) DO UPDATE SET sealed=excluded.sealed, updated_at=excluded.updated_at`, sealed, now)
	return err
}

// saveStaged writes staged orders and withdrawals with the calls that place
// them.
func (s *LedgerStore) saveStaged(tx *sql.Tx, now int64) error {
	for _, o := range s.StagedOrders() {
		blob, err := sealOrder(o, s.p.userPriv, s.p.userPub)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO orders_full(order_id, call_id, sealed, created_at, updated_at) VALUES(?,?,?,?,?)
			ON CONFLICT(order_id) DO UPDATE SET call_id=excluded.call_id, sealed=excluded.sealed, updated_at=excluded.updated_at`,
			o.OrderID, o.CallID, blob, now, now); err != nil {
			return err
		}
	}
	for _, w := range s.StagedWithdrawals() {
		blob, err := sealWithdrawal(w, s.p.userPriv, s.p.userPub)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO withdrawals_full(withdrawal_id, call_id, sealed, updated_at) VALUES(?,?,?,?)
			ON CONFLICT(withdrawal_id) DO UPDATE SET call_id=excluded.call_id, sealed=excluded.sealed, updated_at=excluded.updated_at`,
			w.WithdrawalID, w.CallID, blob, now); err != nil {
			return err
		}
	}
	return nil
}

func readSealed[K comparable](tx *sql.Tx, query string) (map[K]string, error) {
	rows, err := tx.Query(query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[K]string{}
	for rows.Next() {
		var k K
		var blob string
		if err := rows.Scan(&k, &blob); err != nil {
			return nil, err
		}
		out[k] = blob
	}
	return out, rows.Err()
}
