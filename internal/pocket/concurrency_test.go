package pocket

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ohstr/nmilat/nipcash"

	"github.com/ohstr/cashctl/internal/billform"
	"github.com/ohstr/cashctl/internal/ledger"
	"github.com/ohstr/cashctl/testsupport/testmint"
)

// addBillAndCall adds a held bill and a write-ahead call spending it, returning
// the call's request id. Each uses a distinct amount so the token (and its w) is
// unique.
func addBillAndCall(t *testing.T, s *LedgerStore, amt uint64) string {
	t.Helper()
	tok := testmint.Bill(t, nipcash.Token{HRP: "lokicash", AttestedAmountMillis: &amt}, "")
	w, err := billform.WalletPubkey(tok)
	if err != nil {
		t.Fatalf("wallet pubkey: %v", err)
	}
	e, err := s.Add(ledger.Entry{Token: tok, WalletPubkey: w, IdentityPubkey: w, AmountMillis: &amt, Status: ledger.StatusHeld})
	if err != nil {
		t.Fatalf("add entry: %v", err)
	}
	rid, err := nipcash.NewRequestID()
	if err != nil {
		t.Fatalf("request id: %v", err)
	}
	if _, err := s.AddCall(ledger.Call{
		RequestID:      rid,
		Method:         "cash_transfer",
		Purpose:        "transfer",
		SourceEntryIDs: []string{e.ID},
		ParamsJSON:     "{}",
	}); err != nil {
		t.Fatalf("add call: %v", err)
	}
	return rid
}

func openAt(t *testing.T, dir, priv string) *LedgerStore {
	t.Helper()
	s, err := OpenLedgerStore(context.Background(), dir, priv, "flokicoin")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func mustSave(t *testing.T, s *LedgerStore) {
	t.Helper()
	if err := s.Save(); err != nil {
		t.Fatalf("save: %v", err)
	}
}

// Two commands on different bills both save, and neither erases the other's
// bill, written-ahead call, handoff or history line.
func TestSave_DifferentBillsBothKept(t *testing.T) {
	priv, _ := testKey(t)
	dir := t.TempDir()
	seed := openAt(t, dir, priv)
	seedRID := addBillAndCall(t, seed, 1000)
	mustSave(t, seed)

	b, c := openAt(t, dir, priv), openAt(t, dir, priv)
	bRID := addBillAndCall(t, b, 2000)
	b.AddHandoff(ledger.Handoff{Handoff: "from-b"})
	b.AppendHistory("test", "from b")
	mustSave(t, b)
	cRID := addBillAndCall(t, c, 3000)
	c.AddHandoff(ledger.Handoff{Handoff: "from-c"})
	c.AppendHistory("test", "from c")
	mustSave(t, c)
	c.AppendHistory("test", "from c again") // a second save must not undo b either
	mustSave(t, c)

	d := openAt(t, dir, priv)
	for name, rid := range map[string]string{"seed": seedRID, "b": bRID, "c": cRID} {
		if _, ok := d.FindCall(ledger.CallIDFor(rid)); !ok {
			t.Errorf("%s's written-ahead call was lost", name)
		}
	}
	if len(d.Entries) != 3 {
		t.Errorf("%d bills stored, want 3", len(d.Entries))
	}
	if len(d.Handoffs) != 2 || d.Handoffs[0].ID == d.Handoffs[1].ID {
		t.Errorf("handoffs = %+v, want both under their own ids", d.Handoffs)
	}
	if len(d.History) != 3 {
		t.Errorf("history = %+v, want all three lines", d.History)
	}
}

// The second of two commands that change one bill is refused and writes
// nothing at all.
func TestSave_SameBillRefused(t *testing.T) {
	priv, _ := testKey(t)
	dir := t.TempDir()
	seed := openAt(t, dir, priv)
	addBillAndCall(t, seed, 1000)
	mustSave(t, seed)
	id := seed.Entries[0].ID

	b, c := openAt(t, dir, priv), openAt(t, dir, priv)
	if err := b.SetStatus(id, ledger.StatusTransferred); err != nil {
		t.Fatal(err)
	}
	mustSave(t, b)
	if err := c.SetStatus(id, ledger.StatusRedeemed); err != nil {
		t.Fatal(err)
	}
	addBillAndCall(t, c, 2000)
	if err := c.Save(); !errors.Is(err, ledger.ErrConcurrentUpdate) {
		t.Fatalf("second change to one bill: %v, want ErrConcurrentUpdate", err)
	}
	d := openAt(t, dir, priv)
	if len(d.Entries) != 1 || d.Entries[0].Status != ledger.StatusTransferred {
		t.Errorf("a refused save changed the store: %+v", d.Entries)
	}
}

// A new call is refused on a bill another command has an open call on, or has
// spent, since this one loaded.
func TestSave_NewCallOnAForeignSourceRefused(t *testing.T) {
	for name, act := range map[string]func(t *testing.T, s *LedgerStore, id string){
		"open call": func(t *testing.T, s *LedgerStore, id string) { addCallOn(t, s, id) },
		"spent": func(t *testing.T, s *LedgerStore, id string) {
			if err := s.SetStatus(id, ledger.StatusTransferred); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			priv, _ := testKey(t)
			dir := t.TempDir()
			seed := openAt(t, dir, priv)
			amt := uint64(1000)
			e, err := seed.Add(ledger.Entry{Token: testmint.Bill(t, nipcash.Token{HRP: "lokicash", AttestedAmountMillis: &amt}, ""), AmountMillis: &amt})
			if err != nil {
				t.Fatal(err)
			}
			id := e.ID
			mustSave(t, seed)

			b, c := openAt(t, dir, priv), openAt(t, dir, priv)
			act(t, b, id)
			mustSave(t, b)
			addCallOn(t, c, id)
			if err := c.Save(); !errors.Is(err, ledger.ErrConcurrentUpdate) {
				t.Fatalf("new call on the bill: %v, want ErrConcurrentUpdate", err)
			}
		})
	}
}

// Two commands taking in one bill: the loser learns it is already held, whether
// the bill is new here or coming back.
func TestSave_SameBillReceivedTwice(t *testing.T) {
	priv, _ := testKey(t)
	dir := t.TempDir()
	amt := uint64(1000)
	bill := testmint.Bill(t, nipcash.Token{HRP: "lokicash", AttestedAmountMillis: &amt}, "")
	receive := func(s *LedgerStore) error {
		if _, err := s.Add(ledger.Entry{Token: bill, AmountMillis: &amt}); err != nil {
			t.Fatal(err)
		}
		return s.Save()
	}
	b, c := openAt(t, dir, priv), openAt(t, dir, priv)
	if err := receive(b); err != nil {
		t.Fatal(err)
	}
	if err := receive(c); !errors.Is(err, ledger.ErrAlreadyHeld) {
		t.Fatalf("second receive: %v, want ErrAlreadyHeld", err)
	}
	if d := openAt(t, dir, priv); len(d.Held()) != 1 {
		t.Fatalf("%d held, want 1", len(d.Held()))
	}
}

// Many commands saving at once lose nothing, whatever the order of their loads
// and saves.
func TestSave_ParallelCommandsLoseNothing(t *testing.T) {
	priv, _ := testKey(t)
	dir := t.TempDir()
	const writers, saves = 8, 6
	amt := uint64(1000)
	bills := make([]string, writers*saves)
	for i := range bills {
		bills[i] = testmint.Bill(t, nipcash.Token{HRP: "lokicash", AttestedAmountMillis: &amt}, "")
	}
	errs := make(chan error, writers)
	for w := range writers {
		go func() {
			errs <- func() error {
				for i := range saves {
					s, err := OpenLedgerStore(context.Background(), dir, priv, "flokicoin")
					if err != nil {
						return err
					}
					_, err = s.Add(ledger.Entry{Token: bills[w*saves+i], AmountMillis: &amt})
					s.AppendHistory("receive", bills[w*saves+i])
					if err == nil {
						err = s.Save()
					}
					_ = s.Close()
					if err != nil {
						return err
					}
				}
				return nil
			}()
		}()
	}
	for range writers {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	d := openAt(t, dir, priv)
	if len(d.Held()) != len(bills) || len(d.History) != len(bills) {
		t.Errorf("%d bills and %d history lines, want %d of each", len(d.Held()), len(d.History), len(bills))
	}
}

// Bills received within one second list in the order they came, after a reload
// and after a later save.
func TestLoad_KeepsReceiveOrder(t *testing.T) {
	priv, _ := testKey(t)
	dir := t.TempDir()
	amt := uint64(1000)
	var want []string
	for range 8 {
		s := openAt(t, dir, priv)
		e, err := s.Add(ledger.Entry{Token: testmint.Bill(t, nipcash.Token{HRP: "lokicash", AttestedAmountMillis: &amt}, ""), AmountMillis: &amt})
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, e.ID)
		mustSave(t, s)
	}
	s := openAt(t, dir, priv)
	_ = s.SetVerified(want[2], true)
	mustSave(t, s)
	var got []string
	for _, e := range openAt(t, dir, priv).Entries {
		got = append(got, e.ID)
	}
	if !slices.Equal(got, want) {
		t.Errorf("order = %v, want %v", got, want)
	}
}

// Both pocket files are private, including one an earlier version left
// readable.
func TestOpen_FilesArePrivate(t *testing.T) {
	priv, _ := testKey(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "pocket-cache.db")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := Open(context.Background(), dir, priv, "flokicoin")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, name := range []string{"pocket-cache.db", "pocket.db"} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("%s is %v, want 0600", name, perm)
		}
	}
}

// addCallOn records a new open call that spends the stored bill id.
func addCallOn(t *testing.T, s *LedgerStore, id string) {
	t.Helper()
	rid, err := nipcash.NewRequestID()
	if err != nil {
		t.Fatalf("request id: %v", err)
	}
	if _, err := s.AddCall(ledger.Call{RequestID: rid, Method: "cash_transfer", Purpose: "transfer", SourceEntryIDs: []string{id}, ParamsJSON: "{}"}); err != nil {
		t.Fatalf("add call: %v", err)
	}
}

// TestLedgerStoreSequentialSavesAdvanceVersion confirms the common single-process
// path is unaffected: repeated Saves on one store (write-ahead then apply) each
// advance the version and succeed, and a fresh reopen can keep saving.
func TestLedgerStoreSequentialSavesAdvanceVersion(t *testing.T) {
	priv, _ := testKey(t)
	dir := t.TempDir()
	ctx := context.Background()

	s, err := OpenLedgerStore(ctx, dir, priv, "flokicoin")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	_ = addBillAndCall(t, s, 1000)
	if err := s.Save(); err != nil {
		t.Fatalf("first save: %v", err)
	}
	// A second save on the SAME store (e.g. write-ahead then apply within one
	// command) must succeed — the store advanced its own captured version.
	_ = addBillAndCall(t, s, 2000)
	if err := s.Save(); err != nil {
		t.Fatalf("second save on same store: %v", err)
	}
	_ = s.Close()

	// A later command (fresh open) loads the current version and can still save.
	s2, err := OpenLedgerStore(ctx, dir, priv, "flokicoin")
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = s2.Close() }()
	_ = addBillAndCall(t, s2, 3000)
	if err := s2.Save(); err != nil {
		t.Fatalf("save after reopen: %v", err)
	}
}
