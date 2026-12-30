package main

import (
	"bytes"
	"os"
	"testing"
	"time"
)

func TestGenerateAndCheck(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("docs", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := generate(false); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"docs/reference.md", "docs/rbac.md"} {
		t.Run(path, func(t *testing.T) {
			read := func() []byte {
				t.Helper()
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				return data
			}
			want := read()
			if !bytes.HasSuffix(want, []byte("\n")) || bytes.HasSuffix(want, []byte("\n\n")) {
				t.Fatal("expected exactly one trailing newline")
			}

			past := time.Unix(1_600_000_000, 0)
			if err := os.Chtimes(path, past, past); err != nil {
				t.Fatal(err)
			}
			for _, check := range []bool{true, false} {
				if err := generate(check); err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(path)
				if err != nil || !info.ModTime().Equal(past) {
					t.Fatalf("check=%t touched an unchanged file: %v, %v", check, info, err)
				}
			}

			stale := bytes.Clone(want)
			stale[0] = '!'
			if err := os.WriteFile(path, stale, 0o644); err != nil {
				t.Fatal(err)
			}
			wantErr := path + " is stale; run go run ./cmd/debux-docs"
			if err := generate(true); err == nil || err.Error() != wantErr || !bytes.Equal(read(), stale) {
				t.Fatalf("check should report drift without rewriting: %v", err)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := generate(true); err == nil || err.Error() != wantErr {
				t.Fatalf("check should report missing file: %v", err)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("check created the missing file")
			}
			if err := generate(false); err != nil || !bytes.Equal(read(), want) {
				t.Fatalf("regeneration did not restore original bytes: %v", err)
			}
		})
	}
}

func BenchmarkCommandReference(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		commandReference()
	}
}
