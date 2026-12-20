package main

import (
	"crypto/sha512"
	"strings"
)

// sha512Crypt returns the $6$ crypt(3) hash of password. Ubuntu's autoinstall
// requires an encrypted password in its identity section, and implementing
// the standard algorithm here keeps Bootbeam dependency-free and working on
// Windows, where crypt(3) does not exist.
func sha512Crypt(password, salt string) string {
	salt = cleanCryptSalt(salt)
	key := []byte(password)
	saltB := []byte(salt)
	keyLen := len(key)
	saltLen := len(saltB)

	// Alternate digest B = SHA512(password + salt + password).
	h := sha512.New()
	h.Write(key)
	h.Write(saltB)
	h.Write(key)
	sumB := h.Sum(nil)

	// Digest A.
	h.Reset()
	h.Write(key)
	h.Write(saltB)
	h.Write(repeatToLen(sumB, keyLen))
	for i := keyLen; i > 0; i >>= 1 {
		if i%2 == 0 {
			h.Write(key)
		} else {
			h.Write(sumB)
		}
	}
	sumA := h.Sum(nil)

	// Sequence P.
	h.Reset()
	for i := 0; i < keyLen; i++ {
		h.Write(key)
	}
	seqP := repeatToLen(h.Sum(nil), keyLen)

	// Sequence S.
	h.Reset()
	for i := 0; i < 16+int(sumA[0]); i++ {
		h.Write(saltB)
	}
	seqS := repeatToLen(h.Sum(nil), saltLen)

	// 5000 rounds of mixing.
	for i := 0; i < 5000; i++ {
		h.Reset()
		if i&1 != 0 {
			h.Write(seqP)
		} else {
			h.Write(sumA)
		}
		if i%3 != 0 {
			h.Write(seqS)
		}
		if i%7 != 0 {
			h.Write(seqP)
		}
		if i&1 != 0 {
			h.Write(sumA)
		} else {
			h.Write(seqP)
		}
		sumA = h.Sum(nil)
	}

	order := [...]byte{
		42, 21, 0, 1, 43, 22, 23, 2, 44, 45, 24, 3,
		4, 46, 25, 26, 5, 47, 48, 27, 6, 7, 49, 28,
		29, 8, 50, 51, 30, 9, 10, 52, 31, 32, 11, 53,
		54, 33, 12, 13, 55, 34, 35, 14, 56, 57, 36, 15,
		16, 58, 37, 38, 17, 59, 60, 39, 18, 19, 61, 40,
		41, 20, 62, 63,
	}
	ordered := make([]byte, len(order))
	for i, at := range order {
		ordered[i] = sumA[at]
	}
	return "$6$" + salt + "$" + cryptB64Encode(ordered)
}

// cleanCryptSalt keeps only characters allowed in a crypt salt and caps its
// length at the 16 bytes SHA-512 crypt uses.
func cleanCryptSalt(s string) string {
	const alphabet = "./0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	var b strings.Builder
	for _, r := range s {
		if strings.ContainsRune(alphabet, r) && b.Len() < 16 {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "bootbeam"
	}
	return b.String()
}

func repeatToLen(src []byte, n int) []byte {
	if n <= 0 || len(src) == 0 {
		return nil
	}
	out := make([]byte, n)
	for i := range out {
		out[i] = src[i%len(src)]
	}
	return out
}

const cryptB64Alphabet = "./0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// cryptB64Encode is the base64 variant used by crypt(3) hashes: each group of
// three bytes is encoded low bits first, with no padding.
func cryptB64Encode(src []byte) string {
	var b strings.Builder
	n := len(src) / 3 * 3
	for i := 0; i < n; i += 3 {
		val := uint32(src[i+2])<<16 | uint32(src[i+1])<<8 | uint32(src[i])
		b.WriteByte(cryptB64Alphabet[val&0x3f])
		b.WriteByte(cryptB64Alphabet[val>>6&0x3f])
		b.WriteByte(cryptB64Alphabet[val>>12&0x3f])
		b.WriteByte(cryptB64Alphabet[val>>18&0x3f])
	}
	switch len(src) - n {
	case 1:
		val := uint32(src[n])
		b.WriteByte(cryptB64Alphabet[val&0x3f])
		b.WriteByte(cryptB64Alphabet[val>>6&0x3f])
	case 2:
		val := uint32(src[n]) | uint32(src[n+1])<<8
		b.WriteByte(cryptB64Alphabet[val&0x3f])
		b.WriteByte(cryptB64Alphabet[val>>6&0x3f])
		b.WriteByte(cryptB64Alphabet[val>>12&0x3f])
	}
	return b.String()
}

// cryptSalt derives a stable 16-character salt for an image and password.
func cryptSalt(imageID, password string) string {
	sum := sha512.Sum512([]byte(imageID + "\x00" + password))
	const alphabet = "0123456789abcdef"
	var b [16]byte
	for i := range b {
		b[i] = alphabet[int(sum[i])%len(alphabet)]
	}
	return string(b[:])
}
