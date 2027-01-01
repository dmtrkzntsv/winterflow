package crypto

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestEncryptIsReadByTheAgent(t *testing.T) {
	keyPath, certPath, _ := writeKeyAndCert(t, t.TempDir())
	pub, err := PublicKeyPointFromCertPath(certPath)
	if err != nil {
		t.Fatal(err)
	}
	var last string
	for _, secret := range []string{"", "hunter2", strings.Repeat("token", 200)} {
		enc, err := Encrypt(pub, secret)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := DecryptWithPrivateKey(keyPath, enc); err != nil || got != secret {
			t.Errorf("decrypted %q, %v; want %q", got, err, secret)
		}
		if enc == last {
			t.Error("two ciphertexts are the same")
		}
		last = enc
	}
}

func TestEncryptRefusesABadKey(t *testing.T) {
	off := make([]byte, rawPubKeyLen)
	off[0], off[64] = 0x04, 1
	for _, key := range []string{"", "not base64!", base64.StdEncoding.EncodeToString([]byte("short")), base64.StdEncoding.EncodeToString(off)} {
		if enc, err := Encrypt(key, "hunter2"); err == nil || enc != "" || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("Encrypt(%q) = %q, %v", key, enc, err)
		}
	}
}
