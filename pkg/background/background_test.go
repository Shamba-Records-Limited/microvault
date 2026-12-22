package background

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/samber/oops"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pkgErrors "github.com/Shamba-Records-Limited/microvault/pkg/errors"
)

type recordHandler struct {
	slog.Handler
	records chan slog.Record
}

func (h recordHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h recordHandler) Handle(_ context.Context, r slog.Record) error {
	h.records <- r
	return nil
}

func TestGo_PanicIsLoggedNotRaised(t *testing.T) {
	records := make(chan slog.Record, 1)
	prev := slog.Default()
	slog.SetDefault(slog.New(recordHandler{Handler: slog.DiscardHandler, records: records}))
	t.Cleanup(func() { slog.SetDefault(prev) })

	Go(context.Background(), "probe", func(context.Context) { panic("boom") })

	var got slog.Record
	select {
	case got = <-records:
	case <-time.After(5 * time.Second):
		t.Fatal("the panic was not logged")
	}
	attrs := map[string]slog.Value{}
	got.Attrs(func(a slog.Attr) bool { attrs[a.Key] = a.Value; return true })
	assert.Equal(t, slog.LevelError, got.Level)
	assert.Equal(t, "probe", attrs["task"].String())
	assert.Contains(t, attrs["stack"].String(), "TestGo_PanicIsLoggedNotRaised", "the stack must name the panicking code")
	err, ok := oops.AsOops(attrs["error"].Any().(error))
	require.True(t, ok)
	assert.Equal(t, pkgErrors.CodePanicRecovered, err.Code())
	assert.ErrorContains(t, err, "boom")
}

func TestGo_RunsTheTask(t *testing.T) {
	done := make(chan struct{})
	Go(context.Background(), "probe", func(context.Context) { close(done) })
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the task never ran")
	}
}
