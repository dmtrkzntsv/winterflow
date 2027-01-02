package recoverykeys

import (
	"regexp"
	"strings"
	"testing"
)

func TestGenerate(t *testing.T) {
	shown := regexp.MustCompile(`^WFR(-[0-9A-HJKMNP-TV-Z]{4}){6}$`)
	seen := map[string]bool{}
	for range 100 {
		k, err := Generate()
		if err != nil {
			t.Fatal(err)
		}
		if !shown.MatchString(k) {
			t.Fatalf("not the shown shape (%d characters)", len(k))
		}
		if seen[k] {
			t.Fatal("the same key twice")
		}
		seen[k] = true
		if _, ok := Hash(k); !ok {
			t.Fatal("a generated key does not hash")
		}
	}
}

func TestHashNormalises(t *testing.T) {
	const key = "WFR-0011-ABCD-EFGH-JKMN-PQRS-TVWX"
	// The browser hashes too: the SHA-256 of the key as it is shown.
	const want = "a68ffcaafdb520739f37c9c783426093387c10fa09f4d3702f3d33d1c03927bd"
	got, ok := Hash(key)
	if !ok || got != want {
		t.Fatalf("Hash = %q, %v", got, ok)
	}
	for _, typed := range []string{
		strings.ToLower(key),
		strings.ReplaceAll(key, "-", ""),
		strings.ReplaceAll(key, "-", " "),
		"  " + key + "\n",
		"wfr oo11 abcd efgh jkmn pqrs tvwx",
		"WFR-00il-ABCD-EFGH-JKMN-PQRS-TVWX",
		"WFR-OoIL-ABCD-EFGH-JKMN-PQRS-TVWX",
		strings.ReplaceAll(key, "-", "\u2013"), // a dash some editor made
	} {
		if got, ok := Hash(typed); !ok || got != want {
			t.Errorf("Hash(%q) = %q, %v", typed, got, ok)
		}
	}
	for _, typed := range []string{
		"", "WFR", key[:len(key)-1], key + "0",
		strings.TrimPrefix(key, "WFR-"),
		"WFX" + key[3:],
		strings.Replace(key, "A", "U", 1),
		strings.Replace(key, "A", "_", 1),
		strings.Replace(key, "A", "\u00e9", 1),
		key + strings.Repeat(" ", 1000),
	} {
		if got, ok := Hash(typed); ok || got != "" {
			t.Errorf("Hash(%q) = %q, %v; not a key", typed, got, ok)
		}
	}
}
