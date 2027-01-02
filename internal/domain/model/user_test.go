package model

import (
	"strings"
	"testing"
)

func TestValidEmail(t *testing.T) {
	for email, want := range map[string]bool{
		"sam@example.com": true, "sam@box": true, strings.Repeat("a", 243) + "@example.com": true,
		"": false, "sam": false, "@example.com": false, "sam@": false, "sam @example.com": false, "sam\t@example.com": false,
		strings.Repeat("a", 244) + "@example.com": false,
	} {
		if got := ValidEmail(email); got != want {
			t.Errorf("%.30q (%d bytes): %v, want %v", email, len(email), got, want)
		}
	}
}
