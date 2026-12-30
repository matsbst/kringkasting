package app_test

import (
	"context"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/matsbst/kringkasting/internal/app"
	"github.com/matsbst/kringkasting/internal/config"
	"github.com/matsbst/kringkasting/internal/retry"
	"github.com/matsbst/kringkasting/internal/store"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// Close must wait for an in-flight catalog refresh to exit before closing the
// database, without persisting retry:catalog backoff.
func TestCloseWaitsForCatalogLoad(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "app.sqlite3")
	started := make(chan struct{})
	var once sync.Once
	tr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		once.Do(func() { close(started) })
		<-req.Context().Done()
		return nil, req.Context().Err()
	})

	ctx, cancel := context.WithCancel(context.Background())
	cfg := config.FromLookup(func(k string) string {
		if k == "KRINGKASTING_DB_PATH" {
			return dbPath
		}
		return ""
	})
	a, err := app.New(ctx, cfg, app.Options{Transport: tr, PageDelay: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}

	a.Catalog.RandomTitles(6)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("catalog load did not start")
	}

	cancel()
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer closeCancel()
	if err := a.Close(closeCtx); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Re-open the database to verify no retry:catalog backoff was persisted.
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r := retry.New(s)
	if got := r.At("catalog"); got != 0 {
		t.Errorf("retry:catalog persisted on Close (deadline %d), want 0", got)
	}
}
