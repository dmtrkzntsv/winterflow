package secretbox

import (
	"errors"
	"testing"
)

// Sealed by New("pinned-secret") before NewFor existed: stored channel URLs
// must keep opening.
const pinnedChannel = "qRmffJSOFewLcA3qLz/wxQDC0X/izHPmz9w9hRUnM6+fpRqx0sEUuJy9tWrdtrmRXJs="

func TestNewForSeparatesPurposes(t *testing.T) {
	channels, err := New("pinned-secret")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := channels.Open(pinnedChannel); err != nil || got != "ntfy://ntfy.sh/example" {
		t.Fatalf("pinned open = %q, %v", got, err)
	}

	a, err := NewFor("pinned-secret", "cloudflare api token")
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewFor("pinned-secret", "something else")
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := a.Seal("token-value")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := a.Open(sealed); err != nil || got != "token-value" {
		t.Fatalf("open = %q, %v", got, err)
	}
	if _, err := b.Open(sealed); !errors.Is(err, ErrUnreadable) {
		t.Errorf("another purpose: err = %v", err)
	}
	if _, err := channels.Open(sealed); !errors.Is(err, ErrCorrupt) {
		t.Errorf("channel box opened it: err = %v", err)
	}
	if _, err := a.Open(pinnedChannel); !errors.Is(err, ErrUnreadable) {
		t.Errorf("purpose box opened a channel URL: err = %v", err)
	}
	if _, err := a.Open("QUJD"); !errors.Is(err, ErrUnreadable) {
		t.Errorf("truncated: err = %v", err)
	}
	const want = "cannot decrypt the stored value (was ENCRYPTION_KEY changed?); enter it again"
	if ErrUnreadable.Error() != want {
		t.Errorf("ErrUnreadable = %q", ErrUnreadable)
	}
	if _, err := NewFor("", "p"); !errors.Is(err, ErrNoSecret) {
		t.Errorf("empty secret: err = %v", err)
	}
	if _, err := NewFor("s", ""); err == nil {
		t.Error("empty purpose accepted")
	}
}
