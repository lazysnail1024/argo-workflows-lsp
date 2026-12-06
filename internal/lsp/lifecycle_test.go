package lsp

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/lazysnail1024/argo-workflows-lsp/internal/applog"
)

type stubLifecycle struct {
	name     string
	events   *[]string
	startErr error
	closeErr error
}

func (s *stubLifecycle) Name() string { return s.name }
func (s *stubLifecycle) Start(context.Context) error {
	*s.events = append(*s.events, "start:"+s.name)
	return s.startErr
}
func (s *stubLifecycle) Close(context.Context) error {
	*s.events = append(*s.events, "close:"+s.name)
	return s.closeErr
}

func TestLifecycleManagerOrderAndRollback(t *testing.T) {
	t.Run("starts in order and closes in reverse", func(t *testing.T) {
		var events []string
		mgr := newLifecycleManager(applog.Discard(), nil,
			&stubLifecycle{name: "a", events: &events},
			&stubLifecycle{name: "b", events: &events},
			&stubLifecycle{name: "c", events: &events},
		)
		if err := mgr.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if err := mgr.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
		want := []string{"start:a", "start:b", "start:c", "close:c", "close:b", "close:a"}
		if !slices.Equal(events, want) {
			t.Fatalf("events = %v, want %v", events, want)
		}
	})

	t.Run("rolls back already started components on start error", func(t *testing.T) {
		var events []string
		boom := errors.New("boom")
		mgr := newLifecycleManager(applog.Discard(), nil,
			&stubLifecycle{name: "a", events: &events},
			&stubLifecycle{name: "b", events: &events, startErr: boom},
			&stubLifecycle{name: "c", events: &events},
		)
		err := mgr.Start(context.Background())
		if !errors.Is(err, boom) {
			t.Fatalf("expected wrapped boom error, got %v", err)
		}
		want := []string{"start:a", "start:b", "close:a"}
		if !slices.Equal(events, want) {
			t.Fatalf("events = %v, want %v", events, want)
		}
	})

	t.Run("aggregates close errors across all components", func(t *testing.T) {
		var events []string
		e1, e2 := errors.New("e1"), errors.New("e2")
		mgr := newLifecycleManager(applog.Discard(), nil,
			&stubLifecycle{name: "a", events: &events, closeErr: e1},
			&stubLifecycle{name: "b", events: &events, closeErr: e2},
		)
		if err := mgr.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		err := mgr.Close(context.Background())
		if !errors.Is(err, e1) || !errors.Is(err, e2) {
			t.Fatalf("expected both close errors, got %v", err)
		}
	})
}

func TestCatalogLifecycleStartCloseIdempotent(t *testing.T) {
	cat, err := newCatalogUnstarted(nil, nil)
	if err != nil {
		t.Fatalf("newCatalogUnstarted: %v", err)
	}
	if cat.Name() != "catalog" {
		t.Fatalf("unexpected catalog name: %q", cat.Name())
	}
	if err := cat.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := cat.Start(context.Background()); err != nil {
		t.Fatalf("second Start: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := cat.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
