package engine

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lowmagic/compa-engine/internal/config"
	"github.com/lowmagic/compa-engine/internal/evidence"
	"github.com/lowmagic/compa-engine/internal/model"
	modelfixture "github.com/lowmagic/compa-engine/internal/model/fixture"
	"github.com/lowmagic/compa-engine/internal/store"
)

type matchingReferences struct {
	id      string
	kind    string
	re      *regexp.Regexp
	docs    map[string]ReferenceDocument
	mu      sync.Mutex
	fetched []string
	onFetch func(id string)
}

func (m *matchingReferences) ServiceID() string { return m.id }

func (m *matchingReferences) Offer() ReferenceOffer {
	return ReferenceOffer{Operations: []string{ReferenceSearch, ReferenceFetch}, Kinds: []string{m.kind}}
}

func (*matchingReferences) Search(context.Context, ReferenceQuery) (ReferenceSearchResult, error) {
	return ReferenceSearchResult{Outcome: SearchComplete}, nil
}

func (m *matchingReferences) Fetch(_ context.Context, ref ReferenceID, page int) (ReferenceDocument, error) {
	m.mu.Lock()
	m.fetched = append(m.fetched, ref.ID)
	doc, ok := m.docs[strings.ToUpper(ref.ID)]
	onFetch := m.onFetch
	m.mu.Unlock()
	if onFetch != nil {
		onFetch(ref.ID)
	}
	if !ok || page != 1 {
		return ReferenceDocument{Outcome: FetchFailed}, nil
	}
	return doc, nil
}

func (m *matchingReferences) ExtractReferences(text string) []ReferenceID {
	var out []ReferenceID
	for _, sub := range m.re.FindAllStringSubmatch(text, -1) {
		out = append(out, ReferenceID{Service: m.id, Kind: m.kind, ID: sub[1]})
	}
	return out
}

func (m *matchingReferences) fetchedIDs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.fetched...)
}

type stagedArtifacts struct {
	mu      sync.Mutex
	root    string
	rootErr error
	atts    []Attachment
}

func (*stagedArtifacts) Name() string { return "staged" }

func (s *stagedArtifacts) Root(context.Context, string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rootErr != nil {
		return "", s.rootErr
	}
	return s.root, nil
}

func (s *stagedArtifacts) Attachments(context.Context, string) ([]Attachment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rootErr != nil {
		return nil, s.rootErr
	}
	return append([]Attachment(nil), s.atts...), nil
}

type countingCases struct {
	kase         Case
	comments     []Comment
	commentCalls atomic.Int32
}

func (*countingCases) Name() string                                 { return "nop" }
func (c *countingCases) Case(context.Context, string) (Case, error) { return c.kase, nil }
func (c *countingCases) Comments(context.Context, string) ([]Comment, error) {
	c.commentCalls.Add(1)
	return c.comments, nil
}

func setWarmPollInterval(t *testing.T, d time.Duration) {
	t.Helper()
	prev := warmPollInterval
	warmPollInterval = d
	t.Cleanup(func() { warmPollInterval = prev })
}

func TestWarmDuringFetch(t *testing.T) {
	setWarmPollInterval(t, 10*time.Millisecond)

	td, err := filepath.Abs("../testdata")
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	artRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// Create a pre-cached attachment directory whose mtime strictly predates fetch,
	// and an in-flight attachment directory whose mtime is in the future so
	// warming must leave it untouched until fetch completes.
	preDir := filepath.Join(artRoot, "0010-precached")
	if err := os.MkdirAll(preDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(preDir, "a.log"), []byte("precached line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-10 * time.Minute)
	if err := os.Chtimes(filepath.Join(preDir, "a.log"), past, past); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(preDir, past, past); err != nil {
		t.Fatal(err)
	}

	inflightDir := filepath.Join(artRoot, "0020-inflight")
	if err := os.MkdirAll(inflightDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inflightDir, "b.log"), []byte("fresh line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(10 * time.Minute)
	if err := os.Chtimes(inflightDir, future, future); err != nil {
		t.Fatal(err)
	}

	kase := companionCase
	kase.Description += " Related article: kb://articles/DOC-100."
	comments := []Comment{
		{ID: "c1", Author: Party{Name: "customer"}, AuthorKind: AuthorCustomer, Created: time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC),
			Body: "Started after upgrade; matches tracker BUG-200 and kb://articles/DOC-100."},
		{ID: "c2", Author: Party{Name: "support"}, AuthorKind: AuthorSupport, Created: time.Date(2026, 10, 2, 14, 30, 0, 0, time.UTC),
			Body: "Requested a fresh must-gather."},
	}
	cases := &countingCases{kase: kase, comments: comments}
	arts := &stagedArtifacts{
		rootErr: ErrNoArtifacts, // Initially missing/unreadable as before fetch grants access.
	}

	refsReady := make(chan struct{})
	var fetchedCount atomic.Int32
	onRefFetch := func(string) {
		if fetchedCount.Add(1) == 2 {
			close(refsReady)
		}
	}
	kb := &matchingReferences{
		id:      "kb",
		kind:    "article",
		re:      regexp.MustCompile(`kb://articles/(DOC-[0-9]+)`),
		onFetch: onRefFetch,
		docs: map[string]ReferenceDocument{
			"DOC-100": {Title: str("Synthetic KB article"), State: str("verified"), Body: "Check DNS forwarding.\n"},
		},
	}
	tracker := &matchingReferences{
		id:      "tracker",
		kind:    "issue",
		re:      regexp.MustCompile(`\b(BUG-[0-9]+)\b`),
		onFetch: onRefFetch,
		docs: map[string]ReferenceDocument{
			"BUG-200": {Title: str("Synthetic tracker issue"), State: str("Open"), Body: "Known CoreDNS timeout.\n"},
		},
	}

	cfgYAML := "apiVersion: compa.lowmag.cc/config/v1alpha1\nkind: Config\n" +
		"experts: {local: [" + filepath.Join(td, "experts") + "]}\n" +
		"routingLibrary: " + filepath.Join(td, "routing", "library.yaml") + "\n" +
		"reasoning:\n  maxEgressClass: local_only\n  models:\n    fixture-model: {provider: fixture, model: fixture-model}\n  profiles:\n    companion: {model: fixture-model}\n    ledger: {model: fixture-model}\n" +
		"comments:\n  style: Plain and direct.\n"
	e, err := New(Options{
		Cases:      cases,
		Artifacts:  arts,
		Home:       home,
		Config:     []byte(cfgYAML),
		References: []ReferenceAdapter{kb, tracker},
	})
	if err != nil {
		t.Fatal(err)
	}

	ledgerCalled := make(chan struct{})
	var ledgerCalls atomic.Int32
	read := updating(reader)
	f := modelfixture.New()
	f.Respond = func(ctx context.Context, r model.Request) (*modelfixture.Answer, error) {
		if isLedgerCall(r) && ledgerCalls.Add(1) == 1 {
			close(ledgerCalled)
		}
		return read(ctx, r)
	}
	e.models = map[string]model.Provider{"fixture": f}

	ctx := t.Context()
	s, err := e.StartSessionWith(ctx, kase.ID, SessionOptions{
		Call: true,
		Fetch: func(ctx context.Context, _ string, warm func()) error {
			warm()
			// Wait for ledger and reference pre-fetches to run while root is still unavailable.
			select {
			case <-ledgerCalled:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for background ledger during fetch")
			}
			select {
			case <-refsReady:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for background reference pre-fetch during fetch")
			}
			// Expose the artifact root mid-fetch with one pre-cached attachment and one in-flight attachment.
			arts.mu.Lock()
			arts.root = artRoot
			arts.rootErr = nil
			arts.atts = []Attachment{
				{Name: "0010-precached", Dir: "0010-precached", State: AttachmentExtracted},
				{Name: "0020-inflight", Dir: "0020-inflight", State: AttachmentExtracted},
			}
			arts.mu.Unlock()

			// Give the poll loop a couple of ticks to count only the pre-cached attachment.
			time.Sleep(45 * time.Millisecond)

			// Verify nothing was written inside the artifact root during fetch.
			entries, err := os.ReadDir(artRoot)
			if err != nil {
				t.Fatal(err)
			}
			for _, ent := range entries {
				if ent.Name() != "0010-precached" && ent.Name() != "0020-inflight" {
					t.Fatalf("warming wrote %q inside artifact root during fetch", ent.Name())
				}
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// Only the pre-cached attachment should have been walked during fetch.
	s.c.reading.Lock()
	walkedDuringFetch := s.c.walked
	s.c.reading.Unlock()
	if walkedDuringFetch != 1 {
		t.Fatalf("walked %d attachments during fetch, want 1 (pre-cached only)", walkedDuringFetch)
	}

	p, err := s.Prepare(ctx, PrepareOptions{Call: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := cases.commentCalls.Load(); got != 1 {
		t.Errorf("Comments() called %d times across warm + Prepare, want 1", got)
	}
	if got := ledgerCalls.Load(); got != 1 {
		t.Errorf("ledger called %d times across warm + Prepare, want 1", got)
	}
	if p.Ledger.Run.Read != 2 || p.Ledger.Items != 2 || p.Ledger.Unread != 0 {
		t.Errorf("prepared ledger = %+v", p.Ledger)
	}
	if got := kb.fetchedIDs(); len(got) != 1 || got[0] != "DOC-100" {
		t.Errorf("kb fetched %v, want [DOC-100]", got)
	}
	if got := tracker.fetchedIDs(); len(got) != 1 || got[0] != "BUG-200" {
		t.Errorf("tracker fetched %v, want [BUG-200]", got)
	}

	// Prepare should walk only the newly completed 0020-inflight attachment (total walked = 2).
	s.c.reading.Lock()
	totalWalked := s.c.walked
	s.c.reading.Unlock()
	if totalWalked != 2 {
		t.Errorf("total attachments walked = %d, want 2 (1 during fetch + 1 delta in Prepare)", totalWalked)
	}

	block, _, err := caseBlock(s.c, s.inventory(), s.SupportName())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"## Referenced documents\n\n2 referenced documents mentioned in the case, pre-fetched (page 1)",
		"· reference document · kb article DOC-100, page 1; \"Synthetic KB article\"; state verified; complete",
		"· reference document · tracker issue BUG-200, page 1; \"Synthetic tracker issue\"; state Open; complete",
	} {
		if !strings.Contains(block, want) {
			t.Errorf("case block missing %q:\n%s", want, block)
		}
	}
	if again, _, err := caseBlock(s.c, s.inventory(), s.SupportName()); err != nil || again != block {
		t.Fatalf("case block rendered twice differs (%v)", err)
	}
	if _, err := s.Talk(ctx, "Status?", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Talk(ctx, "Any updates?", nil); err != nil {
		t.Fatal(err)
	}
	reqs := companionRequests(f)
	if i := messageStarting(reqs[len(reqs)-1], "# Case update"); i >= 0 {
		t.Errorf("second turn unexpectedly sent a case update:\n%s", reqs[len(reqs)-1].Messages[i].Text)
	}
}

func TestWarmDuringFetchBarredAccountRefusesModelsAndLookups(t *testing.T) {
	setWarmPollInterval(t, 10*time.Millisecond)

	home := t.TempDir()
	barredFile := filepath.Join(t.TempDir(), "barred.txt")
	if err := os.WriteFile(barredFile, []byte("999999\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	kase := companionCase
	kase.Account = Party{Name: "Barred Corp", Number: "999999"}
	kase.Description += " Mentioning kb://articles/DOC-100."
	comments := []Comment{
		{ID: "c1", Author: Party{Name: "customer"}, AuthorKind: AuthorCustomer, Created: time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC),
			Body: "Also mentions kb://articles/DOC-100."},
	}
	cases := &countingCases{kase: kase, comments: comments}
	arts := &stagedArtifacts{rootErr: ErrNoArtifacts}
	kb := &matchingReferences{
		id:   "kb",
		kind: "article",
		re:   regexp.MustCompile(`kb://articles/(DOC-[0-9]+)`),
		docs: map[string]ReferenceDocument{
			"DOC-100": {Title: str("Synthetic KB article"), Body: "Body.\n"},
		},
	}

	cfgYAML := "apiVersion: compa.lowmag.cc/config/v1alpha1\nkind: Config\n" +
		"reasoning:\n  maxEgressClass: local_only\n" +
		"  barredAccounts:\n    list: " + barredFile + "\n" +
		"  models:\n    fixture-model: {provider: fixture, model: fixture-model}\n" +
		"  profiles:\n    companion: {model: fixture-model}\n    ledger: {model: fixture-model}\n"
	e, err := New(Options{
		Cases:      cases,
		Artifacts:  arts,
		Home:       home,
		Config:     []byte(cfgYAML),
		References: []ReferenceAdapter{kb},
	})
	if err != nil {
		t.Fatal(err)
	}
	f := modelfixture.New()
	f.Respond = updating(reader)
	e.models = map[string]model.Provider{"fixture": f}

	s, err := e.StartSessionWith(t.Context(), kase.ID, SessionOptions{
		Call: true,
		Fetch: func(_ context.Context, _ string, warm func()) error {
			warm()
			time.Sleep(40 * time.Millisecond)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	p, err := s.Prepare(t.Context(), PrepareOptions{Call: true})
	if err != nil {
		t.Fatal(err)
	}
	if p.Ledger.Blocked == "" {
		t.Fatal("expected barred account to block ledger")
	}
	if len(f.Requests()) != 0 {
		t.Errorf("barred account made %d model calls, want 0", len(f.Requests()))
	}
	if got := kb.fetchedIDs(); len(got) != 0 {
		t.Errorf("barred account fetched external references %v, want none", got)
	}
	if len(s.Comments()) != 1 {
		t.Errorf("local comment reading stored %d comments, want 1", len(s.Comments()))
	}
}

func TestWarmDuringFetchCaseStorageAdoptsHomeStore(t *testing.T) {
	setWarmPollInterval(t, 10*time.Millisecond)

	home := t.TempDir()
	artRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	kase := companionCase
	kase.Description += " Mentioning kb://articles/DOC-100."
	cases := &countingCases{kase: kase, comments: companionComments}
	arts := &stagedArtifacts{rootErr: ErrNoArtifacts}

	refFetched := make(chan struct{})
	kb := &matchingReferences{
		id:      "kb",
		kind:    "article",
		re:      regexp.MustCompile(`kb://articles/(DOC-[0-9]+)`),
		onFetch: func(string) { close(refFetched) },
		docs: map[string]ReferenceDocument{
			"DOC-100": {Title: str("Synthetic KB article"), Body: "Body.\n"},
		},
	}

	cfgYAML := "apiVersion: compa.lowmag.cc/config/v1alpha1\nkind: Config\n" +
		"storage:\n  location: case\n" +
		"reasoning:\n  maxEgressClass: local_only\n  models:\n    fixture-model: {provider: fixture, model: fixture-model}\n  profiles:\n    companion: {model: fixture-model}\n    ledger: {model: fixture-model}\n"
	e, err := New(Options{
		Cases:      cases,
		Artifacts:  arts,
		Home:       home,
		Config:     []byte(cfgYAML),
		References: []ReferenceAdapter{kb},
	})
	if err != nil {
		t.Fatal(err)
	}
	f := modelfixture.New()
	f.Respond = updating(reader)
	e.models = map[string]model.Provider{"fixture": f}

	s, err := e.StartSessionWith(t.Context(), kase.ID, SessionOptions{
		Call: true,
		Fetch: func(_ context.Context, _ string, warm func()) error {
			warm()
			select {
			case <-refFetched:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for warm reference fetch")
			}
			if _, err := os.Stat(filepath.Join(artRoot, store.CaseDirName(store.LoginName()))); err == nil {
				t.Fatal("the case store existed in artifact root before fetch finished")
			}
			arts.mu.Lock()
			arts.root = artRoot
			arts.rootErr = nil
			arts.mu.Unlock()
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	wantDir := filepath.Join(artRoot, store.CaseDirName(store.LoginName()))
	if got := s.Store().Dir; got != wantDir {
		t.Errorf("store dir = %q, want %q", got, wantDir)
	}
	refs, err := readingOf(s.c, evidence.TypeReferenceDocument)
	if err != nil || len(refs) != 1 {
		t.Errorf("adopted store holds %d pre-fetched reference docs (%v), want 1", len(refs), err)
	}
	if got := config.StoreLocationCase; e.config.StoreLocation() != got {
		t.Errorf("store location = %q, want %q", e.config.StoreLocation(), got)
	}
}

func TestWarmDuringFetchSkipsModelCallsOnReopenedCase(t *testing.T) {
	home := t.TempDir()
	artRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	kase := companionCase
	cases := &countingCases{
		kase: kase,
		comments: []Comment{
			{ID: "c1", Author: Party{ID: "u1", Name: "Alice"}, AuthorKind: AuthorCustomer, Visibility: VisibilityPublic, Created: time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC), Body: "First comment."},
		},
	}
	arts := &stagedArtifacts{
		root: artRoot,
		atts: []Attachment{{Name: "0010-logs", Dir: "0010-logs", State: AttachmentExtracted}},
	}
	if err := os.MkdirAll(filepath.Join(artRoot, "0010-logs"), 0o700); err != nil {
		t.Fatal(err)
	}

	cfgYAML := "apiVersion: compa.lowmag.cc/config/v1alpha1\nkind: Config\n" +
		"reasoning:\n  maxEgressClass: local_only\n  models:\n    fixture-model: {provider: fixture, model: fixture-model}\n  profiles:\n    companion: {model: fixture-model}\n    ledger: {model: fixture-model}\n"
	e, err := New(Options{
		Cases:     cases,
		Artifacts: arts,
		Home:      home,
		Config:    []byte(cfgYAML),
	})
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	read := updating(reader)
	f := modelfixture.New()
	f.Respond = func(ctx context.Context, r model.Request) (*modelfixture.Answer, error) {
		calls.Add(1)
		if isLedgerCall(r) {
			return read(ctx, r)
		}
		return &modelfixture.Answer{Pieces: []string{"Initial orientation.\n"}}, nil
	}
	e.models = map[string]model.Provider{"fixture": f}

	// Initial session creates a stored conversation.
	s1, err := e.StartSession(t.Context(), kase.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s1.Prepare(t.Context(), PrepareOptions{Call: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := s1.Orient(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}

	// Add a new comment and a new attachment to simulate reopening a case that
	// runs Fetch to sync newly uploaded attachments.
	cases.comments = append(cases.comments, Comment{
		ID: "c2", Author: Party{ID: "u1", Name: "Alice"}, AuthorKind: AuthorCustomer,
		Visibility: VisibilityPublic, Created: time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC),
		Body: "Uploaded a new archive.",
	})
	callsBeforeReopen := calls.Load()

	s2, err := e.StartSessionWith(t.Context(), kase.ID, SessionOptions{
		Call: true,
		Fetch: func(_ context.Context, _ string, warm func()) error {
			warm()
			if err := os.MkdirAll(filepath.Join(artRoot, "0020-new-logs"), 0o700); err != nil {
				return err
			}
			arts.mu.Lock()
			arts.atts = append(arts.atts, Attachment{Name: "0020-new-logs", Dir: "0020-new-logs", State: AttachmentExtracted})
			arts.mu.Unlock()
			time.Sleep(30 * time.Millisecond)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()

	if got := calls.Load() - callsBeforeReopen; got != 0 {
		t.Fatalf("reopening with Fetch made %d model calls during warm, want 0", got)
	}
	if len(s2.atts) != 2 {
		t.Fatalf("reopened session has %d attachments, want 2: %+v", len(s2.atts), s2.atts)
	}
}
