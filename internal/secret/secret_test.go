package secret

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newBox(t *testing.T) *Box {
	t.Helper()
	b, err := New(GenerateKey())
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSealOpenRoundTrip(t *testing.T) {
	b := newBox(t)
	sealed, err := b.Seal("hunter2", AD("instance", 3))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(sealed), "hunter2") {
		t.Fatal("the plaintext survived in the ciphertext")
	}
	got, err := b.Open(sealed, AD("instance", 3))
	if err != nil {
		t.Fatal(err)
	}
	if got != "hunter2" {
		t.Fatalf("opened %q", got)
	}
}

// The associated data binds a ciphertext to its row, so a value copied
// between rows will not open.
func TestCiphertextIsBoundToItsRow(t *testing.T) {
	b := newBox(t)
	sealed, err := b.Seal("hunter2", AD("instance", 3))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Open(sealed, AD("instance", 4)); err != ErrUndecryptable {
		t.Fatalf("err = %v, want ErrUndecryptable", err)
	}
	if _, err := b.Open(sealed, AD("prowlarr", 3)); err != ErrUndecryptable {
		t.Fatalf("err = %v, want ErrUndecryptable", err)
	}
}

func TestSealUsesAFreshNonce(t *testing.T) {
	b := newBox(t)
	a, _ := b.Seal("same", AD("instance", 1))
	c, _ := b.Seal("same", AD("instance", 1))
	if string(a) == string(c) {
		t.Fatal("two seals of the same value are identical; the nonce is not random")
	}
}

func TestOpenUnderTheWrongKeyFails(t *testing.T) {
	sealed, err := newBox(t).Seal("hunter2", AD("instance", 1))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := newBox(t).Open(sealed, AD("instance", 1)); err != ErrUndecryptable {
		t.Fatalf("err = %v, want ErrUndecryptable", err)
	}
}

func TestOpenRejectsTruncatedAndTamperedInput(t *testing.T) {
	b := newBox(t)
	sealed, err := b.Seal("hunter2", AD("instance", 1))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Open(sealed[:4], AD("instance", 1)); err != ErrUndecryptable {
		t.Fatalf("truncated: err = %v", err)
	}
	tampered := append([]byte(nil), sealed...)
	tampered[len(tampered)-1] ^= 0xff
	if _, err := b.Open(tampered, AD("instance", 1)); err != ErrUndecryptable {
		t.Fatalf("tampered: err = %v", err)
	}
}

func TestKeyEncoding(t *testing.T) {
	key := GenerateKey()
	decoded, err := Decode(Encode(key) + "\n")
	if err != nil {
		t.Fatal(err)
	}
	if string(decoded) != string(key) {
		t.Fatal("the key did not round-trip")
	}
	if _, err := Decode("not base64!!"); err == nil {
		t.Fatal("expected invalid base64 to be rejected")
	}
	if _, err := Decode("c2hvcnQ="); err == nil {
		t.Fatal("expected a short key to be rejected")
	}
}

func TestNewRejectsWrongKeyLength(t *testing.T) {
	if _, err := New([]byte("too short")); err == nil {
		t.Fatal("expected a wrong-length key to be rejected")
	}
}

func TestResolveGeneratesAKeyFileOnce(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "tm.db")

	key, source, err := Resolve("", "", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(source, "generated:") {
		t.Fatalf("source = %q, want a generated key", source)
	}
	info, err := os.Stat(dbPath + ".key")
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("key file mode = %o, want 0600", perm)
	}

	// A second call must reuse it, or every restart would orphan the
	// stored credentials.
	again, source, err := Resolve("", "", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(again) != string(key) {
		t.Fatal("the generated key was not reused")
	}
	if !strings.HasPrefix(source, "file:") {
		t.Fatalf("source = %q, want the existing file", source)
	}
}

func TestResolvePrefersInlineThenFile(t *testing.T) {
	dir := t.TempDir()
	inline := Encode(GenerateKey())

	key, source, err := Resolve(inline, "", filepath.Join(dir, "tm.db"))
	if err != nil {
		t.Fatal(err)
	}
	if source != "config" || Encode(key) != inline {
		t.Fatalf("source = %q", source)
	}

	keyFile := filepath.Join(dir, "custom.key")
	fileKey := GenerateKey()
	if err := os.WriteFile(keyFile, []byte(Encode(fileKey)), 0o600); err != nil {
		t.Fatal(err)
	}
	key, source, err = Resolve("", keyFile, filepath.Join(dir, "tm.db"))
	if err != nil {
		t.Fatal(err)
	}
	if string(key) != string(fileKey) || !strings.Contains(source, "custom.key") {
		t.Fatalf("source = %q", source)
	}
}

func TestRedact(t *testing.T) {
	if Redact("") != "" {
		t.Fatal("an empty value should stay empty")
	}
	if got := Redact("hunter2"); got != "<redacted>" || strings.Contains(got, "hunter2") {
		t.Fatalf("Redact leaked the value: %q", got)
	}
}
