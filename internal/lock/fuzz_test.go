package lock

import (
	"bytes"
	"reflect"
	"testing"
)

// FuzzDecode checks that any input either decodes or produces diagnostics,
// never panics, and that a decoded lock encodes to a stable form that decodes
// back to the same lock.
func FuzzDecode(f *testing.F) {
	f.Add([]byte(sampleText))
	f.Add(sample().Encode())
	f.Add((&Lock{CompilerMin: "0.0.0-dev", RegistryDigest: dig}).Encode())
	f.Add([]byte("lock_version: 2\n"))
	f.Fuzz(func(t *testing.T, src []byte) {
		l, diags := Decode(FileName, src)
		if l == nil {
			if !diags.HasErrors() {
				t.Fatal("no lock and no errors")
			}
			return
		}
		if len(diags) > 0 {
			t.Fatalf("a lock and diagnostics: %v", diags)
		}
		out := l.Encode()
		l2, diags := Decode(FileName, out)
		if l2 == nil {
			t.Fatalf("re-decoding the encoded lock failed: %v\n%s", diags, out)
		}
		if !reflect.DeepEqual(l, l2) {
			t.Fatalf("round trip changed the lock:\n%#v\n%#v", l, l2)
		}
		if !bytes.Equal(out, l2.Encode()) {
			t.Fatal("Encode isn't stable")
		}
	})
}
