package pocket

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/ohstr/cashctl/internal/billform"
	"github.com/ohstr/cashctl/internal/ledger"
)

// LedgerStore is the pocket-backed implementation of ledger.Store — approach A'
// of the pocket-ledger migration (the plan's §8). Rather than re-implement the
// 24 ledger methods over the event-sourced pocket (which would have to emulate the
// old ledger's load/mutate-pointers/Save-flush lifecycle and would silently drop
// cmd's in-place mutations, or lose the random ids that Call.SourceEntryIDs
// reference — a double-spend hazard), it EMBEDS a real in-memory *ledger.Ledger as
// the working buffer: every read/mutation (Add/Find/Held/SetStatus/AddCall/
// FindCall/OpenCallFor/AddHandoff/...) is the battle-tested in-memory method,
// reused UNCHANGED, so ids + linkage + every cashctl-only field are preserved by
// construction.
//
// Only persistence swaps:
//   - Save() (save.go) persists the embedded ledger to the pocket instead of
//     cashctl.db — the changed rows, in one atomic transaction over the NIP-44-sealed faithful tables
//     (entries_full/pending_calls/handoffs), encrypt-to-self so no secret is ever
//     cleartext at rest (the plan's risk 17).
//   - Open loads the in-memory ledger back from those sealed tables, byte-identical.
//   - the derived-id gate (InsertDerived/...) goes to pocket-cache.db's derived_ids
//     (overriding the embedded ledger's cashctl.db-backed ones).
//
// The pure-NIP-CP 9525 projection into pocket.db (the universal/syncable copy that
// P5 sync / P6 serve consume) is written by Project. It is NOT needed
// for cmd correctness: the sealed tables are cmd's source of truth and reload the
// in-memory ledger faithfully.
type LedgerStore struct {
	*ledger.Ledger
	p   *Pocket
	ctx context.Context
	// base is what Save diffs against (save.go).
	base *baseline
}

var _ ledger.Store = (*LedgerStore)(nil)

// OpenLedgerStore opens the pocket under dir and returns it as a ledger.Store with
// the in-memory ledger reconstructed from the faithful sealed tables. userPriv is
// the wallet key (the pocket is encrypted to it); chain is the default chain
// stamped on a call that carries none.
func OpenLedgerStore(ctx context.Context, dir, userPriv, chain string) (*LedgerStore, error) {
	// Cache-only (sqlite): the A′ ledger path never touches the bbolt pocket.db
	// event store, so opening it would take its single-writer lock for nothing and
	// deadlock the nested loads withdraw/order make. ctx/chain are accepted for
	// signature stability but unused here (no event store, no journal).
	p, err := OpenLedgerOnly(dir, userPriv)
	if err != nil {
		return nil, err
	}
	s, err := newLedgerStore(ctx, p)
	if err != nil {
		p.Close()
		return nil, err
	}
	return s, nil
}

// Close releases the underlying pocket (the bbolt single-writer lock + the
// cache) — a command MUST defer this so the next command can open the store.
func (s *LedgerStore) Close() error { s.p.Close(); return nil }

// ZapEventFor returns the Cash Zap (kind-9522) stored with the held bill a token
// spells, "" when none — the pocket equivalent of the package-level
// ledger.ZapEventFor, read over the embedded ledger's faithful entries instead of
// cashctl.db. It picks the same row that func's ORDER BY would: a live
// (held/redeeming/zap_claiming) row first, then a non-duplicate, then the latest.
func (s *LedgerStore) ZapEventFor(token string) (string, error) {
	w, err := billform.WalletPubkey(token)
	if err != nil {
		return "", nil
	}
	best := -1
	for i := range s.Entries {
		if s.Entries[i].WalletPubkey != w {
			continue
		}
		if best < 0 || zapRowBetter(s.Entries[i], i, s.Entries[best], best) {
			best = i
		}
	}
	if best < 0 {
		return "", nil
	}
	return s.Entries[best].ZapEvent, nil
}

// zapRowBetter reports whether entry a (at slice index ai) outranks b (bi) under
// ledger.ZapEventFor's order: a live status first, then a non-duplicate, then the
// latest row (higher slice index ≈ higher rowid).
func zapRowBetter(a ledger.Entry, ai int, b ledger.Entry, bi int) bool {
	if al, bl := ledger.Live(a.Status), ledger.Live(b.Status); al != bl {
		return al
	}
	if ad, bd := a.Status == ledger.StatusDuplicate, b.Status == ledger.StatusDuplicate; ad != bd {
		return !ad
	}
	return ai > bi
}

// loadLedger reconstructs the in-memory *ledger.Ledger from the faithful sealed
// tables (byte-identical: ids, linkage, and the cashctl-only fields the NIP-CP
// 9525 cannot carry), with the baseline Save diffs against. Entries and calls
// keep the order they were first saved in.
func loadLedger(p *Pocket) (*ledger.Ledger, *baseline, error) {
	priv, pub := p.userPriv, p.userPub
	fbPriv, fbPub := p.fallbackPriv, p.fallbackPub
	l := &ledger.Ledger{}
	base := &baseline{
		entries:  map[string]baseRow[ledger.Entry]{},
		calls:    map[string]baseRow[ledger.Call]{},
		handoffs: map[int64]baseRow[ledger.Handoff]{},
	}

	blobs, err := p.Cache.sealedInOrder("entries_full")
	if err != nil {
		return nil, nil, err
	}
	for _, blob := range blobs {
		e, err := openEntry(blob, priv, pub)
		fallback := err != nil
		if fallback {
			if e, err = openEntryFB(blob, priv, pub, fbPriv, fbPub); err != nil {
				return nil, nil, err
			}
		}
		l.Entries = append(l.Entries, e)
		base.entries[e.ID] = baseRow[ledger.Entry]{clone(e), blob, fallback}
	}
	// 0.7.0 and earlier rewrote the table sorted by id, so the time received
	// orders those; rows of one second keep the table's order.
	sort.SliceStable(l.Entries, func(i, j int) bool { return l.Entries[i].ReceivedAt < l.Entries[j].ReceivedAt })

	if blobs, err = p.Cache.sealedInOrder("pending_calls"); err != nil {
		return nil, nil, err
	}
	for _, blob := range blobs {
		c, err := openCall(blob, priv, pub)
		fallback := err != nil
		if fallback {
			if c, err = openCallFB(blob, priv, pub, fbPriv, fbPub); err != nil {
				return nil, nil, err
			}
		}
		l.Calls = append(l.Calls, c)
		base.calls[c.RequestID] = baseRow[ledger.Call]{clone(c), blob, fallback}
	}
	sort.SliceStable(l.Calls, func(i, j int) bool { return l.Calls[i].CreatedAt < l.Calls[j].CreatedAt })

	if blobs, err = p.Cache.sealedInOrder("handoffs"); err != nil {
		return nil, nil, err
	}
	for _, blob := range blobs {
		h, err := openHandoff(blob, priv, pub)
		fallback := err != nil
		if fallback {
			if h, err = openHandoffFB(blob, priv, pub, fbPriv, fbPub); err != nil {
				return nil, nil, err
			}
		}
		l.Handoffs = append(l.Handoffs, h)
		base.handoffs[h.ID] = baseRow[ledger.Handoff]{clone(h), blob, fallback}
	}

	// History (cashctl wallet history) is display-only: load it best-effort so a
	// decode hiccup never fails the funds load.
	if blob, ok, herr := p.Cache.SealedHistory(); herr == nil && ok {
		if h, oerr := openHistoryLogFB(blob, priv, pub, fbPriv, fbPub); oerr == nil {
			l.History = h
		}
	}
	base.history = len(l.History)
	return l, base, nil
}

// ---- orders / withdrawals (a separate lazily-loaded funds collection, read &
// written on demand over the sealed orders_full/withdrawals_full tables). These
// OVERRIDE the embedded *ledger.Ledger's cashctl.db-backed methods. The staged
// path (StageOrder/StageWithdrawal) is promoted from the embed and flushed in
// Save (above). encrypt-to-self: the secret fields live inside the sealed blob. ----

func (s *LedgerStore) PutOrder(o ledger.Order) error {
	if o.CreatedAt == 0 {
		o.CreatedAt = time.Now().Unix()
	}
	blob, err := sealOrder(o, s.p.userPriv, s.p.userPub)
	if err != nil {
		return err
	}
	return s.p.Cache.PutSealedOrder(o.OrderID, o.CallID, blob, o.CreatedAt, time.Now().Unix())
}

func (s *LedgerStore) openOrderRow(r SealedOrderRow, ok bool, err error) (ledger.Order, bool, error) {
	if err != nil || !ok {
		return ledger.Order{}, ok, err
	}
	o, err := openOrderFB(r.Sealed, s.p.userPriv, s.p.userPub, s.p.fallbackPriv, s.p.fallbackPub)
	return o, err == nil, err
}

func (s *LedgerStore) FindOrder(id string) (ledger.Order, bool, error) {
	r, ok, err := s.p.Cache.SealedOrderByID(id)
	return s.openOrderRow(r, ok, err)
}

func (s *LedgerStore) OrderForCall(callID string) (ledger.Order, bool, error) {
	r, ok, err := s.p.Cache.SealedOrderByCall(callID)
	return s.openOrderRow(r, ok, err)
}

func (s *LedgerStore) Orders() ([]ledger.Order, error) {
	rows, err := s.p.Cache.SealedOrders()
	if err != nil {
		return nil, err
	}
	out := make([]ledger.Order, 0, len(rows))
	for _, r := range rows {
		o, err := openOrderFB(r.Sealed, s.p.userPriv, s.p.userPub, s.p.fallbackPriv, s.p.fallbackPub)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, nil
}

func (s *LedgerStore) DeleteOrder(id string) error { return s.p.Cache.DeleteSealedOrder(id) }

func (s *LedgerStore) PutWithdrawal(w ledger.Withdrawal) error {
	blob, err := sealWithdrawal(w, s.p.userPriv, s.p.userPub)
	if err != nil {
		return err
	}
	return s.p.Cache.PutSealedWithdrawal(w.WithdrawalID, w.CallID, blob, time.Now().Unix())
}

func (s *LedgerStore) openWithdrawalRow(r SealedWithdrawalRow, ok bool, err error) (ledger.Withdrawal, bool, error) {
	if err != nil || !ok {
		return ledger.Withdrawal{}, ok, err
	}
	w, err := openWithdrawalFB(r.Sealed, s.p.userPriv, s.p.userPub, s.p.fallbackPriv, s.p.fallbackPub)
	return w, err == nil, err
}

func (s *LedgerStore) FindWithdrawal(id string) (ledger.Withdrawal, bool, error) {
	r, ok, err := s.p.Cache.SealedWithdrawalByID(id)
	return s.openWithdrawalRow(r, ok, err)
}

func (s *LedgerStore) WithdrawalForCall(callID string) (ledger.Withdrawal, bool, error) {
	r, ok, err := s.p.Cache.SealedWithdrawalByCall(callID)
	return s.openWithdrawalRow(r, ok, err)
}

func (s *LedgerStore) Withdrawals() ([]ledger.Withdrawal, error) {
	rows, err := s.p.Cache.SealedWithdrawals()
	if err != nil {
		return nil, err
	}
	out := make([]ledger.Withdrawal, 0, len(rows))
	for _, r := range rows {
		w, err := openWithdrawalFB(r.Sealed, s.p.userPriv, s.p.userPub, s.p.fallbackPriv, s.p.fallbackPub)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, nil
}

// ---- derived-id gate (cross-process re-placement lock) over pocket-cache.db's
// derived_ids table (stage 3a-i), overriding the embedded ledger's cashctl.db one.
// INSERT OR IGNORE + RowsAffected is the lock and is driver-agnostic: a second
// insert of the same id affects no row = the "already recorded" answer the old
// ledger gives via ErrDerivedRecorded. LOCAL_ONLY precious state (risk 19). ----

func (s *LedgerStore) InsertDerived(requestID, parent string, deadline *int64, keepUntil int64) error {
	var d any
	if deadline != nil {
		d = *deadline
	}
	res, err := s.p.Cache.db.Exec(
		`INSERT OR IGNORE INTO derived_ids(id, parent_request_id, deadline, keep_until) VALUES(?,?,?,?)`,
		requestID, parent, d, keepUntil)
	if err != nil {
		return fmt.Errorf("pocket ledgerstore: insert derived %s: %w", requestID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ledger.ErrDerivedRecorded // already recorded: another run placed it
	}
	return nil
}

func (s *LedgerStore) RemoveDerived(requestID string) error {
	_, err := s.p.Cache.db.Exec(`DELETE FROM derived_ids WHERE id = ?`, requestID)
	return err
}

func (s *LedgerStore) DerivedParent(requestID string) (string, error) {
	var parent string
	err := s.p.Cache.db.QueryRow(`SELECT parent_request_id FROM derived_ids WHERE id = ?`, requestID).Scan(&parent)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return parent, err
}

func (s *LedgerStore) DerivedRecorded(requestID string) (bool, error) {
	var one int
	err := s.p.Cache.db.QueryRow(`SELECT 1 FROM derived_ids WHERE id = ?`, requestID).Scan(&one)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("pocket ledgerstore: derived recorded %s: %w", requestID, err)
	default:
		return true, nil
	}
}

// VerifyWritten is the store-aware write-ahead durability read-back: re-read the
// call FRESH from the sealed pending_calls table (a true on-disk read, not the
// in-memory buffer) and apply the identical compare the cashctl.db path does
// (ledger.VerifyCallReadBack). The guarantee a bill-creating call is durable in
// pocket-cache.db before it is sent — the pocket equivalent of
// ledger.VerifyWritten's fresh-connection read.
func (s *LedgerStore) VerifyWritten(want ledger.Call) error {
	sealed, err := s.p.Cache.SealedCalls()
	if err != nil {
		return err
	}
	blob, ok := sealed[want.RequestID]
	if !ok {
		return fmt.Errorf("ledger: call %s was not written", want.CallID)
	}
	got, err := openCallFB(blob, s.p.userPriv, s.p.userPub, s.p.fallbackPriv, s.p.fallbackPub)
	if err != nil {
		return err
	}
	return ledger.VerifyCallReadBack(got, want)
}
