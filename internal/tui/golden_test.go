package tui

import (
	"bytes"
	"context"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
)

// update rewrites the committed goldens: go test ./internal/tui -run Golden -update
var update = flag.Bool("update", false, "rewrite testdata/golden/*.ans")

// assertGolden compares got with testdata/golden/<name>.ans byte for byte,
// or rewrites that file under -update. The goldens are the ANSI frames that
// get rendered to PNG for the README and social previews.
func assertGolden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", "golden", name+".ans")
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run with -update to create it)", err)
	}
	if !bytes.Equal(want, []byte(got)) {
		t.Errorf("%s differs from %s (run with -update if the change is intended)\n--- want\n%s\n--- got\n%s",
			name, path, ansi.Strip(string(want)), ansi.Strip(got))
	}
}

// TestGoldenScreens pins a few full frames at 110×36.
func TestGoldenScreens(t *testing.T) {
	const w, h = 110, 36
	svc, _ := testService(t)
	acct, _, _ := svc.Lookup(context.Background(), "SHA256:demo-0")

	t.Run("splash", func(t *testing.T) {
		m := shotModel(t, svc, nil, w, h)
		if m.screen != scrSplash {
			t.Fatalf("screen %v, want the splash", m.screen)
		}
		// Five seconds in: the tagline has typed out, so no cursor blinks.
		m.born = fixedNow.Add(-5 * time.Second)
		m.frame = 0
		out := m.View().Content
		if plain := ansi.Strip(out); !strings.Contains(plain, bridgeTag) || !strings.Contains(plain, "terminal dwellers, and everyone else") {
			t.Errorf("splash lacks the bridge or the full tagline:\n%s", plain)
		}
		assertGolden(t, "splash-110x36", out)
	})
	t.Run("home", func(t *testing.T) {
		m := shotModel(t, svc, &acct, w, h, "enter")
		assertGolden(t, "home-110x36", m.View().Content)
	})
	t.Run("thread-rich", func(t *testing.T) {
		m := shotModel(t, svc, &acct, w, h, "enter", "enter", "enter")
		assertGolden(t, "thread-rich-110x36", m.View().Content)
	})
}
