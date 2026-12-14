package api

import (
	"strings"
	"testing"
)

func TestReadableDetail(t *testing.T) {
	l := "2026-12-14T22:10:01.123Z\tINFO\texchange/collection.go:225\tCollecting Directory\t{\"category\": \"email\", \"dir\": \"Inbox/Receipts\"}"
	if got := readableDetail(l); !strings.Contains(got, "▶ email Inbox/Receipts") {
		t.Fatalf("got %q", got)
	}

	l = "2026-12-14T22:10:05.000Z\tINFO\tobserve/observe.go:600\tuploading\t{\"category\": \"email\", \"dir\": \"Inbox\", \"count_items\": 3000}"
	if got := readableDetail(l); !strings.Contains(got, "Inbox: 3000 items so far") {
		t.Fatalf("got %q", got)
	}

	if got := readableDetail("2026-12-14T22:10:05.000Z\tDEBUG\tx.go:1\tnoise\t{}"); got != "" {
		t.Fatalf("noise not filtered: %q", got)
	}
}
