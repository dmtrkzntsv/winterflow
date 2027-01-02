package command

import (
	"strings"
	"testing"
)

func TestRecoveryCreateValidate(t *testing.T) {
	hash := strings.Repeat("0a", 32)
	ok := RecoveryCreateRequest{ID: "0d6f3c2e-1b7a", Label: "laptop", Hash: hash, MadeBy: "a@example.test", MadeByID: "0d6f3c2e-0000-7000-8000-000000000001"}
	for name, change := range map[string]func(*RecoveryCreateRequest){
		"as it is":         func(*RecoveryCreateRequest) {},
		"no maker id":      func(r *RecoveryCreateRequest) { r.MadeByID = "" },
		"no label":         func(r *RecoveryCreateRequest) { r.Label = "" },
		"100 bytes, space": func(r *RecoveryCreateRequest) { r.Label = " " + strings.Repeat("é", 50) + "\n" },
	} {
		r := ok
		change(&r)
		if err := r.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, change := range map[string]func(*RecoveryCreateRequest){
		"no id":              func(r *RecoveryCreateRequest) { r.ID = "" },
		"short id":           func(r *RecoveryCreateRequest) { r.ID = "abc" },
		"id with a path":     func(r *RecoveryCreateRequest) { r.ID = "../../etc/passwd" },
		"101 bytes":          func(r *RecoveryCreateRequest) { r.Label = strings.Repeat("x", 101) },
		"two lines":          func(r *RecoveryCreateRequest) { r.Label = "a\nb" },
		"a line separator":   func(r *RecoveryCreateRequest) { r.Label = "a\u2028b" },
		"a terminal escape":  func(r *RecoveryCreateRequest) { r.Label = "a\x1b[2Jb" },
		"no hash":            func(r *RecoveryCreateRequest) { r.Hash = "" },
		"63 characters":      func(r *RecoveryCreateRequest) { r.Hash = hash[1:] },
		"upper case":         func(r *RecoveryCreateRequest) { r.Hash = strings.ToUpper(hash) },
		"not hex":            func(r *RecoveryCreateRequest) { r.Hash = "g" + hash[1:] },
		"hash and a newline": func(r *RecoveryCreateRequest) { r.Hash = hash + "\n" },
		"nobody":             func(r *RecoveryCreateRequest) { r.MadeBy = "" },
		"made by two lines":  func(r *RecoveryCreateRequest) { r.MadeBy = "a\nb" },
		"made by too long":   func(r *RecoveryCreateRequest) { r.MadeBy = strings.Repeat("a", 321) },
		"maker id two lines": func(r *RecoveryCreateRequest) { r.MadeByID = "a\nb" },
		"maker id too long":  func(r *RecoveryCreateRequest) { r.MadeByID = strings.Repeat("a", 321) },
	} {
		r := ok
		change(&r)
		err := r.Validate()
		if err == nil {
			t.Errorf("%s: accepted", name)
		} else if r.Hash != "" && strings.Contains(err.Error(), strings.TrimSpace(r.Hash)) {
			t.Errorf("%s: the error quotes the hash", name)
		}
	}
	if got := (RecoveryCreateRequest{Label: " my laptop\n"}).Normalized().Label; got != "my laptop" {
		t.Errorf("label = %q", got)
	}
	if (RecoveryDeleteRequest{ID: "abc"}).Validate() == nil || (RecoveryDeleteRequest{ID: "0d6f3c2e"}).Validate() != nil {
		t.Error("delete checks the id wrongly")
	}
}

// All three may wait for the key file's lock, so none holds up the bridge.
// Create and delete change something, so their outcome must arrive.
func TestRecoveryTransport(t *testing.T) {
	for typ, outlives := range map[Type]bool{TypeRecoveryList: false, TypeRecoveryCreate: true, TypeRecoveryDelete: true} {
		if !typ.OffBridge() || typ.Detached() || typ.OutlivesStream() != outlives {
			t.Errorf("%s: OffBridge %v, Detached %v, OutlivesStream %v", typ, typ.OffBridge(), typ.Detached(), typ.OutlivesStream())
		}
	}
}
