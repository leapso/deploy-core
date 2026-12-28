package s3

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
)

// Format of encrypted archives (documented so they can be decrypted without Deploy,
// see `deploy-core decrypt-backup`):
//
//	"DPLYBK1\n" | salt (16 B) | blocks
//	block = length (4 B, big endian, high bit = last block) | AES-256-GCM(plaintext ≤ 64 KiB)
//
// Key = PBKDF2-SHA256(passphrase, salt, 210,000 iterations). Nonce = 4 zero bytes
// + block counter (8 B): a block can be neither moved nor truncated.
const (
	magic      = "DPLYBK1\n"
	chunkSize  = 64 * 1024
	iterations = 210_000
	lastFlag   = 1 << 31
)

func deriveKey(pass string, salt []byte) (cipher.AEAD, error) {
	key, err := pbkdf2.Key(sha256.New, pass, salt, iterations, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func nonce(n uint64) []byte {
	b := make([]byte, 12)
	binary.BigEndian.PutUint64(b[4:], n)
	return b
}

// Encrypt copies src, encrypted, into dst.
func Encrypt(dst io.Writer, src io.Reader, pass string) error {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return err
	}
	aead, err := deriveKey(pass, salt)
	if err != nil {
		return err
	}
	if _, err := dst.Write(append([]byte(magic), salt...)); err != nil {
		return err
	}
	buf := make([]byte, chunkSize)
	next := make([]byte, chunkSize)
	n, rerr := io.ReadFull(src, buf)
	var counter uint64
	for {
		if rerr != nil && rerr != io.EOF && rerr != io.ErrUnexpectedEOF {
			return rerr
		}
		m, nerr := 0, rerr
		if rerr == nil {
			m, nerr = io.ReadFull(src, next)
		}
		last := rerr != nil || (m == 0 && (nerr == io.EOF || nerr == io.ErrUnexpectedEOF))
		ct := aead.Seal(nil, nonce(counter), buf[:n], []byte{boolByte(last)})
		hdr := uint32(len(ct))
		if last {
			hdr |= lastFlag
		}
		var h [4]byte
		binary.BigEndian.PutUint32(h[:], hdr)
		if _, err := dst.Write(h[:]); err != nil {
			return err
		}
		if _, err := dst.Write(ct); err != nil {
			return err
		}
		if last {
			return nil
		}
		counter++
		buf, next = next, buf
		n, rerr = m, nerr
	}
}

func boolByte(b bool) byte {
	if b {
		return 1
	}
	return 0
}

// Decrypt returns the plaintext, to be closed. src is closed at the same time if it can be.
func Decrypt(src io.Reader, pass string) (io.ReadCloser, error) {
	head := make([]byte, len(magic)+16)
	if _, err := io.ReadFull(src, head); err != nil {
		return nil, errTruncated
	}
	if string(head[:len(magic)]) != magic {
		return nil, errors.New("this file is not an encrypted Deploy backup")
	}
	aead, err := deriveKey(pass, head[len(magic):])
	if err != nil {
		return nil, err
	}
	return &decrypter{src: src, aead: aead, buf: make([]byte, chunkSize+aead.Overhead())}, nil
}

var errTruncated = errors.New("incomplete backup")

type decrypter struct {
	src     io.Reader
	aead    cipher.AEAD
	buf     []byte // encrypted block, decrypted in place
	plain   []byte // left to read
	counter uint64
	last    bool
}

func (d *decrypter) Read(p []byte) (int, error) {
	for len(d.plain) == 0 {
		if d.last {
			return 0, io.EOF
		}
		if err := d.next(); err != nil {
			return 0, err
		}
	}
	n := copy(p, d.plain)
	d.plain = d.plain[n:]
	return n, nil
}

func (d *decrypter) next() error {
	var h [4]byte
	if _, err := io.ReadFull(d.src, h[:]); err != nil {
		return errTruncated
	}
	v := binary.BigEndian.Uint32(h[:])
	size, last := int64(v&^lastFlag), v&lastFlag != 0
	if size > int64(len(d.buf)) {
		return errors.New("damaged backup")
	}
	ct := d.buf[:size]
	if _, err := io.ReadFull(d.src, ct); err != nil {
		return errTruncated
	}
	pt, err := d.aead.Open(ct[:0], nonce(d.counter), ct, []byte{boolByte(last)})
	if err != nil {
		return errors.New("wrong passphrase or damaged backup")
	}
	d.plain, d.last = pt, last
	d.counter++
	return nil
}

func (d *decrypter) Close() error {
	if c, ok := d.src.(io.Closer); ok {
		return c.Close()
	}
	return nil
}
