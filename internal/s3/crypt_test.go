package s3

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"
)

func TestCrypt(t *testing.T) {
	for _, n := range []int{0, 1, chunkSize - 1, chunkSize, chunkSize + 1, 3 * chunkSize} {
		plain := bytes.Repeat([]byte{7}, n)
		var enc bytes.Buffer
		if err := Encrypt(&enc, bytes.NewReader(plain), "phrase"); err != nil {
			t.Fatal(err)
		}
		read := func(b []byte, pass string) ([]byte, error) {
			r, err := Decrypt(bytes.NewReader(b), pass)
			if err != nil {
				return nil, err
			}
			defer r.Close()
			return io.ReadAll(r)
		}
		if got, err := read(enc.Bytes(), "phrase"); err != nil || !bytes.Equal(got, plain) {
			t.Fatalf("%d bytes: %v", n, err)
		}
		if _, err := read(enc.Bytes(), "other"); err == nil {
			t.Error("wrong passphrase accepted")
		}
		if _, err := read(enc.Bytes()[:enc.Len()-1], "phrase"); err == nil {
			t.Error("truncated file accepted")
		}
		bad := bytes.Clone(enc.Bytes()) // oversized block length
		binary.BigEndian.PutUint32(bad[len(magic)+16:], 0x7fffffff)
		if _, err := read(bad, "phrase"); err == nil {
			t.Error("oversized block accepted")
		}
	}
}
