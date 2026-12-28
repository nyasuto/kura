package main

import (
	"bytes"
	"context"
	"errors"
	"log"
	"testing"

	"github.com/nyasuto/kura/internal/store"
)

func TestSweepIsLogged(t *testing.T) {
	ended, end := context.WithCancel(t.Context())
	end()
	removed := store.Swept{Contents: 2, Bytes: 10}
	const removedLine = "removed 2 unused contents (10 bytes)\n"
	for name, tt := range map[string]struct {
		ctx   context.Context
		swept store.Swept
		err   error
		want  string
	}{
		"nothing to do": {t.Context(), store.Swept{}, nil, ""},
		"removed":       {t.Context(), removed, nil, removedLine},
		"failed":        {t.Context(), store.Swept{}, errors.New("reason"), "failed to remove unused contents: reason\n"},
		"failed later":  {t.Context(), removed, errors.New("reason"), removedLine + "failed to remove unused contents: reason\n"},
		"shutting down": {ended, removed, context.Canceled, removedLine},
	} {
		var logged bytes.Buffer
		logSweep(tt.ctx, func(context.Context) (store.Swept, error) { return tt.swept, tt.err }, log.New(&logged, "", 0))
		if logged.String() != tt.want {
			t.Errorf("%s: logged %q, want %q", name, &logged, tt.want)
		}
	}
}
