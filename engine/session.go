package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lowmagic/compa-engine/internal/config"
	"github.com/lowmagic/compa-engine/internal/evidence"
	"github.com/lowmagic/compa-engine/internal/invocations"
	"github.com/lowmagic/compa-engine/internal/store"
)

// warmPollInterval is how often background warming checks whether a
// running fetch has readable pre-cached attachments. A variable so tests
// can shorten it.
var warmPollInterval = 2 * time.Second

// SessionOptions configure how StartSessionWith opens a case's session,
// including optional background warming while Fetch fetches its artifacts.
type SessionOptions struct {
	// Fetch, where set, runs before the session's final attachment list is
	// read (for example, offering and running ArtifactFetcher.Fetch when
	// Root returns ErrNoArtifacts). Calling warm inside Fetch once the
	// fetch itself begins warms the case's home store in the background —
	// comments, pre-cached attachments, and, when Call is set, the case
	// ledger and referenced documents — without writing to the artifact
	// directory while Fetch runs.
	Fetch func(ctx context.Context, id string, warm func()) error
	// Call says a model call follows opening (as PrepareOptions.Call
	// does), so warming may start the case ledger and pre-fetch referenced
	// documents when the barred-accounts gate allows.
	Call bool
}

// Session is a case open in the chat: what the chat reads of the case and
// does to it goes through the session.
type Session struct {
	*caseStore
	// kase and atts are the case as StartSession read it before the chat
	// started, for the readings that follow in the background.
	kase Case
	atts []Attachment
	// chosen is the model and effort the engineer chose for the session's
	// calls, nil for the companion's profile; inv the inventory
	// ReadInventory last made, which conversations are shown; job the
	// ledger's run StartLedger began last.
	mu             sync.Mutex
	chosen         *config.ProfileChoice
	inv            *Inventory
	job            *LedgerJob
	warmedComments bool
	warmedLedger   *LedgerJob
	warmedRefs     map[string]bool
	// ledger runs one UpdateLedger at a time, so two runs never read the
	// same comments; refs runs one warmReferences at a time.
	ledger sync.Mutex
	refs   sync.Mutex
}

// StartSession reads a case to the point the chat can start: the
// case from its source, its store, and its details and
// attachment list. ReadComments and ReadCounts read the rest in the
// background. fetch, where not nil, runs between the case's read and its
// final attachment listing, warming the case in the home store while it
// runs. Close closes the case's store.
func (e *Engine) StartSession(ctx context.Context, id string, fetch func(ctx context.Context, id string) error) (*Session, error) {
	var o SessionOptions
	if fetch != nil {
		o = SessionOptions{
			Call: true,
			Fetch: func(ctx context.Context, id string, warm func()) error {
				warm()
				return fetch(ctx, id)
			},
		}
	}
	return e.StartSessionWith(ctx, id, o)
}

// StartSessionWith is StartSession with explicit fetch-warming options.
func (e *Engine) StartSessionWith(ctx context.Context, id string, o SessionOptions) (*Session, error) {
	s, err := e.startSessionCase(ctx, id, o)
	if err != nil {
		return nil, err
	}
	if _, err := e.sweepHome(); err != nil {
		s.c.notes = append(s.c.notes, fmt.Sprintf("warning: sweeping old stores: %v", err))
	}
	return s, nil
}

// startedSession is the session of a case startCase read.
func (e *Engine) startedSession(sc startedCase) *Session {
	return &Session{caseStore: &CaseStore{e: e, c: sc.c}, kase: sc.kase, atts: sc.list.atts}
}

// startedCase is a case read as far as it is before anything waits on
// its comments or its walk: its details and attachment list.
type startedCase struct {
	c    *openCase
	kase Case
	list acquired
}

// startCase reads a case to the point its session can start:
// the case from its source, its store, and the reading
// of its details and attachment list, which costs no walk. fetch, where
// not nil, runs between the case's read and its store's making, so a
// case folder it fetches is where the store goes.
func (e *Engine) startCase(ctx context.Context, id string, fetch func(context.Context, string) error) (startedCase, error) {
	// The case is read before a store is made, so a mistyped case number
	// leaves nothing behind.
	kase, err := e.cases.Case(ctx, id)
	if err != nil {
		return startedCase{}, err
	}
	if fetch != nil {
		if err := fetch(ctx, id); err != nil {
			return startedCase{}, err
		}
	}
	c, err := e.open(ctx, id, true)
	if err != nil {
		return startedCase{}, err
	}
	a, err := e.readList(ctx, c, kase)
	if err != nil {
		c.Close()
		return startedCase{}, err
	}
	return startedCase{c: c, kase: kase, list: a}, nil
}

func (e *Engine) startSessionCase(ctx context.Context, id string, o SessionOptions) (*Session, error) {
	kase, err := e.cases.Case(ctx, id)
	if err != nil {
		return nil, err
	}
	if o.Fetch == nil {
		c, err := e.open(ctx, id, true)
		if err != nil {
			return nil, err
		}
		a, err := e.readList(ctx, c, kase)
		if err != nil {
			c.Close()
			return nil, err
		}
		return e.startedSession(startedCase{c: c, kase: kase, list: a}), nil
	}

	var (
		warmOnce sync.Once
		wg       sync.WaitGroup
		warmSess *Session
	)
	wctx, wcancel := context.WithCancel(ctx)
	defer wcancel()

	warm := func() {
		warmOnce.Do(func() {
			if existingRoot, rerr := e.artifacts.Root(wctx, id); rerr == nil && existingRoot != "" {
				if _, inHome, lerr := e.storeLocation(existingRoot, id); lerr != nil || !inHome {
					return
				}
			}
			fetchStart := time.Now()
			wc, err := e.openHomeOnly(wctx, id, kase)
			if err != nil {
				return
			}
			warmSess = &Session{caseStore: &CaseStore{e: e, c: wc}, kase: kase}
			wg.Add(2)
			go func() {
				defer wg.Done()
				if err := warmSess.ReadComments(wctx); err != nil {
					return
				}
				warmSess.setWarmedComments(true)
				reopened, err := warmSess.HasConversation(wctx)
				if err != nil || reopened || !o.Call {
					return
				}
				if warmSess.LedgerBlocked(wctx) == "" {
					warmSess.setWarmedLedger(warmSess.StartLedger(ctx, nil, nil))
				}
				warmSess.warmReferences(wctx)
			}()
			go func() {
				defer wg.Done()
				e.pollPreCached(wctx, wc, id, fetchStart)
			}()
		})
	}

	stopWarmedSession := func() {
		if warmSess == nil {
			return
		}
		if lj := warmSess.takeWarmedLedger(); lj != nil {
			lj.Cancel()
			<-lj.Done()
		}
		_ = warmSess.Close()
	}

	fetchErr := o.Fetch(ctx, id, warm)
	wcancel()
	wg.Wait()
	if fetchErr != nil {
		stopWarmedSession()
		return nil, fetchErr
	}

	if warmSess == nil {
		c, err := e.open(ctx, id, true)
		if err != nil {
			return nil, err
		}
		a, err := e.readList(ctx, c, kase)
		if err != nil {
			c.Close()
			return nil, err
		}
		return e.startedSession(startedCase{c: c, kase: kase, list: a}), nil
	}

	root, err := e.artifacts.Root(ctx, id)
	var rootErr error
	if errors.Is(err, ErrNoArtifacts) {
		root, rootErr, err = "", err, nil
	}
	if err != nil {
		stopWarmedSession()
		return nil, err
	}
	_, inHome, err := e.storeLocation(root, id)
	if err != nil {
		stopWarmedSession()
		return nil, err
	}
	if inHome {
		warmSess.c.root, warmSess.c.rootErr = root, rootErr
		a, err := e.readList(ctx, warmSess.c, kase)
		if err != nil {
			stopWarmedSession()
			return nil, err
		}
		warmSess.atts = a.atts
		return warmSess, nil
	}

	// storage.location is case and the case folder now exists: stop the
	// home store cleanly (keeping all finished ledger batches, comments,
	// reference fetches and pre-cached counts/inventory) and let open
	// adopt it into the case folder.
	hadComments := warmSess.hasWarmedComments()
	hadRefs := warmSess.copyWarmedRefs()
	stopWarmedSession()
	c, err := e.open(ctx, id, true)
	if err != nil {
		return nil, err
	}
	a, err := e.readList(ctx, c, kase)
	if err != nil {
		c.Close()
		return nil, err
	}
	s := e.startedSession(startedCase{c: c, kase: kase, list: a})
	s.warmedComments = hadComments
	s.warmedRefs = hadRefs
	return s, nil
}

// openHomeOnly opens the case's store under the engineer's home directory
// with no artifact root attached, so warming during fetch never writes to
// the artifact directory before fetch completes.
func (e *Engine) openHomeOnly(ctx context.Context, id string, kase Case) (*openCase, error) {
	dir, _, err := store.Location("", e.home, id, "")
	if err != nil {
		return nil, err
	}
	st, err := store.Open(dir, id, store.Options{})
	if err != nil {
		return nil, err
	}
	c := newOpenCase(id, "", dir, true, st)
	c.rootErr = ErrNoArtifacts
	if _, err := e.readList(ctx, c, kase); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// pollPreCached periodically checks whether the artifact directory already
// holds readable attachments whose modification times strictly predate
// fetchStart, and warms their counts and inventory into wc without ever
// writing to the artifact directory or touching files fetch is writing.
func (e *Engine) pollPreCached(ctx context.Context, wc *openCase, id string, fetchStart time.Time) {
	seen := map[string]bool{}
	tryOnce := func() {
		if ctx.Err() != nil {
			return
		}
		root, err := e.artifacts.Root(ctx, id)
		if err != nil || root == "" {
			return
		}
		atts, err := e.attachments(ctx, id)
		if err != nil || len(atts) == 0 {
			return
		}
		var preCached []Attachment
		newAny := false
		for _, a := range atts {
			if !preCachedAttachment(root, a, fetchStart) {
				continue
			}
			preCached = append(preCached, a)
			if !seen[countKey(a)] {
				newAny = true
			}
		}
		if !newAny || len(preCached) == 0 {
			return
		}
		_, cErr := e.readCountsAt(ctx, wc, root, preCached)
		_, iErr := e.readInventoryAt(ctx, wc, root, preCached)
		if cErr == nil && iErr == nil {
			for _, a := range preCached {
				seen[countKey(a)] = true
			}
		}
	}

	tryOnce()
	t := time.NewTicker(warmPollInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			tryOnce()
		}
	}
}

func preCachedAttachment(root string, a Attachment, fetchStart time.Time) bool {
	if a.Path == "" && a.Dir == "" {
		return false
	}
	if a.Path != "" {
		info, err := os.Lstat(filepath.Join(root, filepath.FromSlash(a.Path)))
		if err != nil || !info.ModTime().Before(fetchStart) {
			return false
		}
	}
	if a.Dir != "" {
		dirPath := filepath.Join(root, filepath.FromSlash(a.Dir))
		info, err := os.Lstat(dirPath)
		if err != nil || !info.IsDir() || !info.ModTime().Before(fetchStart) {
			return false
		}
		f, err := os.Open(dirPath)
		if err != nil {
			return false
		}
		_ = f.Close()
	}
	return true
}

// warmReferences pre-fetches page 1 of referenced documents mentioned in
// the case's description and non-excluded comments through adapters that
// implement ReferenceMatcher, respecting the barred-accounts gate.
func (s *Session) warmReferences(ctx context.Context) {
	if s.c.chat || !s.e.hasReferenceMatchers() {
		return
	}
	s.refs.Lock()
	defer s.refs.Unlock()
	if err := s.e.lookupAllowed(ctx, s.c, true); err != nil {
		return
	}
	refs, err := s.e.extractCaseReferences(s.c)
	if err != nil || len(refs) == 0 {
		return
	}

	var kept []evidence.Item
	have := map[string]bool{}
	if ids, err := readingOf(s.c, evidence.TypeReferenceDocument); err == nil {
		for _, id := range ids {
			it, err := s.c.ev.Get(id)
			if err != nil {
				continue
			}
			kept = append(kept, it)
			first, _, _ := strings.Cut(it.Note, ";")
			have[strings.ToUpper(strings.TrimSpace(first))] = true
		}
	}

	for _, ref := range refs {
		if ctx.Err() != nil {
			return
		}
		key := strings.ToUpper(fmt.Sprintf("%s %s %s, page 1", ref.Service, ref.Kind, ref.ID))
		if have[key] || s.wasRefAttempted(key) {
			continue
		}
		s.markRefAttempted(key)
		it, read, err := s.e.fetch(ctx, s.c, ref, 1, true)
		if err != nil {
			if ctx.Err() != nil {
				s.unmarkRefAttempted(key)
				return
			}
			continue
		}
		if read {
			have[key] = true
			kept = append(kept, it)
			_, _ = replaceInReading(s.c, evidence.TypeReferenceDocument, kept)
		}
	}
}

func (s *Session) setWarmedComments(v bool) {
	s.mu.Lock()
	s.warmedComments = v
	s.mu.Unlock()
}

func (s *Session) hasWarmedComments() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.warmedComments
}

func (s *Session) consumeWarmedComments() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	ok := s.warmedComments
	s.warmedComments = false
	return ok
}

func (s *Session) setWarmedLedger(j *LedgerJob) {
	s.mu.Lock()
	s.warmedLedger = j
	s.mu.Unlock()
}

func (s *Session) takeWarmedLedger() *LedgerJob {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.warmedLedger
	s.warmedLedger = nil
	return j
}

func (s *Session) wasRefAttempted(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.warmedRefs[key]
}

func (s *Session) markRefAttempted(key string) {
	s.mu.Lock()
	if s.warmedRefs == nil {
		s.warmedRefs = map[string]bool{}
	}
	s.warmedRefs[key] = true
	s.mu.Unlock()
}

func (s *Session) unmarkRefAttempted(key string) {
	s.mu.Lock()
	delete(s.warmedRefs, key)
	s.mu.Unlock()
}

func (s *Session) copyWarmedRefs() map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.warmedRefs) == 0 {
		return nil
	}
	cp := make(map[string]bool, len(s.warmedRefs))
	for k, v := range s.warmedRefs {
		cp[k] = v
	}
	return cp
}

// Close stops the ledger's run StartLedger began, if it still runs, and
// waits for it, then closes the case's store.
func (s *Session) Close() error {
	if j := s.ledgerJob(); j != nil {
		j.Cancel()
		<-j.Done()
	}
	return s.c.Close()
}

// inventory is the inventory ReadInventory last made, nil before.
func (s *Session) inventory() *Inventory {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inv
}

// ledgerJob is the ledger's run StartLedger began last, nil before.
func (s *Session) ledgerJob() *LedgerJob {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.job
}

// CaseID is the case's number.
func (s *Session) CaseID() string { return s.c.id }

// ReadComments reads the case's comments from its source, saying why it
// could not; what was read before stands.
func (s *Session) ReadComments(ctx context.Context) error {
	cms, err := s.e.cases.Comments(ctx, s.c.id)
	if err == nil {
		_, err = s.e.readComments(s.c, s.kase, cms)
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		err = fmt.Errorf("the case's comments could not be read: %w; what was read before stands", err)
	}
	return err
}

// ReadCounts counts the attachments StartSession listed, saying why it
// could not.
func (s *Session) ReadCounts(ctx context.Context) error {
	_, err := s.e.readCounts(ctx, s.c, s.atts)
	if err != nil && !errors.Is(err, context.Canceled) {
		err = fmt.Errorf("the attachments could not be counted: %w", err)
	}
	return err
}

// Intentions are the deployment's intentions a comment is drafted for.
func (s *Session) Intentions() []Intention { return s.e.config.Comments.Intentions }

// Invocation is the record of one invocation, by its ID.
func (s *Session) Invocation(id string) (InvocationRecord, error) {
	return invocations.Get(s.c.st.DB(), id)
}
