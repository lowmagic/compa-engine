package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lowmagic/compa-engine/internal/companion"
	"github.com/lowmagic/compa-engine/internal/model"
	modelfixture "github.com/lowmagic/compa-engine/internal/model/fixture"
	"github.com/lowmagic/compa-engine/internal/store"
)

// chatEngine is an engine whose companion is the fixture provider, with
// the deployment's barred-accounts list at list where one is given.
func chatEngine(t *testing.T, list string) (*Engine, *modelfixture.Provider) {
	t.Helper()
	barred := ""
	if list != "" {
		barred = "  barredAccounts: {list: " + list + "}\n"
	}
	e, err := New(Options{Cases: StubCases("../testdata/cases"), Artifacts: LocalDir(t.TempDir()), Home: t.TempDir(), Config: []byte("apiVersion: compa.lowmag.cc/config/v1alpha1\nkind: Config\nreasoning:\n  maxEgressClass: local_only\n" + barred +
		"  models:\n    fixture-model: {provider: fixture, model: fixture-model}\n  profiles:\n    companion: {model: fixture-model}\n")})
	if err != nil {
		t.Fatal(err)
	}
	f := modelfixture.New()
	e.models = map[string]model.Provider{"fixture": f}
	return e, f
}

// TestChatOverADirectoryUnderAList: a troubleshooting chat with no case
// holds no case's data, so its calls go out under a barred-accounts list;
// over a directory of artifacts, whose account cannot be checked, the list
// refuses every call, and there is no override to give. Without a list it
// runs.
func TestChatOverADirectoryUnderAList(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "journal.log"), []byte("synthetic line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	e, f := chatEngine(t, barredList(t, "1000000001"))
	alone, err := e.StartChat(ctx, "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer alone.Close()
	if _, err := alone.Talk(ctx, "How do I read a vmcore?", nil); err != nil {
		t.Errorf("a chat with no directory: %v", err)
	}
	over, err := e.StartChat(ctx, "dir-chat", dir)
	if err != nil {
		t.Fatal(err)
	}
	defer over.Close()
	calls := len(f.Requests())
	if _, err := over.Talk(ctx, "What does the journal say?", nil); !errors.Is(err, companion.ErrBarred) {
		t.Errorf("a chat over a directory under a list: %v, want refused", err)
	}
	if n := len(f.Requests()) - calls; n != 0 {
		t.Errorf("the model was called %d times for the directory", n)
	}

	free, f2 := chatEngine(t, "")
	open, err := free.StartChat(ctx, "", dir)
	if err != nil {
		t.Fatal(err)
	}
	defer open.Close()
	if _, err := open.Talk(ctx, "What does the journal say?", nil); err != nil || len(f2.Requests()) != 1 {
		t.Errorf("with no list: %v, %d calls", err, len(f2.Requests()))
	}
}

// A chat's name names its store's directory, so it is checked as a case ID
// is: a name that would reach outside the chats' directory, or name none,
// is refused before anything is made.
func TestChatNameIsChecked(t *testing.T) {
	e, _ := chatEngine(t, "")
	for _, name := range []string{"../escaped", "..", "a/b", "-x", "a\\b"} {
		s, err := e.StartChat(context.Background(), name, "")
		if err == nil {
			s.Close()
		}
		if !errors.Is(err, ErrInvalidCaseID) {
			t.Errorf("chat %q: %v, want refused as an invalid name", name, err)
		}
	}
	share := filepath.Join(e.home, ".local", "share", "compa")
	if entries, _ := os.ReadDir(share); len(entries) != 0 {
		t.Errorf("refused names left %v in %s", entries, share)
	}
}

// A chat's directory is kept with it by its real path: the chat resumed
// without --dir is over it again, and with the same directory, through a
// link too, it opens; with another, or with one where the chat began
// without, it is refused, so a chat's evidence never mixes two roots.
func TestChatKeepsItsDirectory(t *testing.T) {
	ctx := context.Background()
	target, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	e, _ := chatEngine(t, "")
	root := func(name, dir string) (string, error) {
		t.Helper()
		s, err := e.StartChat(ctx, name, dir)
		if err != nil {
			return "", err
		}
		defer s.Close()
		return s.c.root, nil
	}

	if got, err := root("over-a-link", link); err != nil || got != target {
		t.Errorf("started over a link: root %q, %v; want %q", got, err, target)
	}
	if got, err := root("over-a-link", ""); err != nil || got != target {
		t.Errorf("resumed without --dir: root %q, %v; want %q", got, err, target)
	}
	if got, err := root("over-a-link", target); err != nil || got != target {
		t.Errorf("resumed with the same directory: root %q, %v", got, err)
	}
	if _, err := root("over-a-link", other); err == nil || !strings.Contains(err.Error(), target) {
		t.Errorf("resumed over another directory: %v, want refused naming %s", err, target)
	}
	if got, err := root("over-a-link", ""); err != nil || got != target {
		t.Errorf("after a refusal: root %q, %v; want %q", got, err, target)
	}

	if got, err := root("no-dir", ""); err != nil || got != "" {
		t.Fatalf("started with no directory: root %q, %v", got, err)
	}
	if _, err := root("no-dir", other); err == nil {
		t.Error("a chat begun with no directory resumed over one")
	}
}

// StartSession and StartChat sweep unused home sessions (cases and chats
// together) past the configured retention or max-sessions cap while keeping
// the session just opened.
func TestStartSessionAndChatSweepHome(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	cfg := []byte("apiVersion: compa.lowmag.cc/config/v1alpha1\nkind: Config\nstorage: {homeRetentionDays: 7, homeMaxSessions: 3}\n")
	e, err := New(Options{Cases: StubCases("../testdata/cases"), Artifacts: LocalDir(t.TempDir()), Home: home, Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	seedCase := func(id string, age time.Duration) string {
		t.Helper()
		dir, _, err := store.Location("", home, id, "")
		if err != nil {
			t.Fatal(err)
		}
		used := now.Add(-age)
		s, err := store.Open(dir, id, store.Options{Now: func() time.Time { return used }})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	seedChat := func(id string, age time.Duration) string {
		t.Helper()
		dir, err := store.ChatLocation(home, id)
		if err != nil {
			t.Fatal(err)
		}
		used := now.Add(-age)
		s, err := store.Open(dir, id, store.Options{Now: func() time.Time { return used }})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	expiredCase := seedCase("90000001", 8*24*time.Hour)
	expiredChat := seedChat("chat-old", 9*24*time.Hour)
	olderCase := seedCase("90000002", 4*24*time.Hour)
	olderChat := seedChat("chat-mid", 3*24*time.Hour)
	recentCase := seedCase("90000003", 1*24*time.Hour)
	recentChat := seedChat("chat-recent", 2*24*time.Hour)

	// Opening case 00000001 leaves 3 sessions total: 00000001 (open), recentCase, recentChat.
	sess, err := e.StartSession(ctx, "00000001", nil)
	if err != nil {
		t.Fatal(err)
	}
	activeCase := sess.Store().Dir
	if err := sess.Close(); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{expiredCase, expiredChat, olderCase, olderChat} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Errorf("StartSession left %s behind: %v", gone, err)
		}
	}
	for _, keep := range []string{activeCase, recentCase, recentChat} {
		if _, err := os.Stat(keep); err != nil {
			t.Errorf("StartSession removed %s: %v", keep, err)
		}
	}

	// Opening a new chat brings total to 4; recentChat (2d) is evicted so 3 remain.
	chatSess, err := e.StartChat(ctx, "chat-live", "")
	if err != nil {
		t.Fatal(err)
	}
	activeChat := chatSess.Store().Dir
	if err := chatSess.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(recentChat); !os.IsNotExist(err) {
		t.Errorf("StartChat left %s behind: %v", recentChat, err)
	}
	for _, keep := range []string{activeChat, activeCase, recentCase} {
		if _, err := os.Stat(keep); err != nil {
			t.Errorf("StartChat removed %s: %v", keep, err)
		}
	}

	// Default config caps at 15 sessions across cases and chats and expires after 7 days.
	defHome := t.TempDir()
	defEng, err := New(Options{Cases: StubCases("../testdata/cases"), Artifacts: LocalDir(t.TempDir()), Home: defHome})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 16 {
		id := fmt.Sprintf("800000%02d", i)
		dir, _, err := store.Location("", defHome, id, "")
		if err != nil {
			t.Fatal(err)
		}
		used := now.Add(-time.Duration(i+1) * time.Hour)
		s, err := store.Open(dir, id, store.Options{Now: func() time.Time { return used }})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
	s, err := defEng.StartChat(ctx, "chat-default-cap", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	caseEntries, err := os.ReadDir(filepath.Join(defHome, store.DirName, "cases"))
	if err != nil {
		t.Fatal(err)
	}
	chatEntries, err := os.ReadDir(filepath.Join(defHome, ".local", "share", "compa", "chats"))
	if err != nil {
		t.Fatal(err)
	}
	if total := len(caseEntries) + len(chatEntries); total != 15 {
		t.Errorf("default cap kept %d sessions (%d cases, %d chats), want 15", total, len(caseEntries), len(chatEntries))
	}
}
