package main

// NTLMv2 session-key derivation for SMB2 message signing.
//
// Windows signs the FSCTL_VALIDATE_NEGOTIATE_INFO request even when signing is
// not otherwise negotiated, and it rejects the reply if the signature does not
// verify. Signing needs the NTLM session key, so Bootbeam derives it from the
// share password it already holds (install.bat sends the same credentials).
//
// Everything here is stdlib only; MD4 is not in the standard library, so it is
// implemented below (RFC 1320).

import (
	"bytes"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rc4"
	"encoding/binary"
	"errors"
	"strings"
	"unicode/utf16"
)

func utf16le(s string) []byte {
	u := utf16.Encode([]rune(s))
	b := make([]byte, len(u)*2)
	for i, v := range u {
		binary.LittleEndian.PutUint16(b[i*2:], v)
	}
	return b
}

func decodeUTF16le(b []byte) string {
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = binary.LittleEndian.Uint16(b[i*2:])
	}
	return string(utf16.Decode(u))
}

func rotl32(v uint32, n uint) uint32 { return v<<n | v>>(32-n) }

// md4Sum is MD4 (RFC 1320), needed for the NTLMv2 password hash.
func md4Sum(msg []byte) [16]byte {
	p := make([]byte, 0, len(msg)+72)
	p = append(p, msg...)
	p = append(p, 0x80)
	for len(p)%64 != 56 {
		p = append(p, 0)
	}
	var l [8]byte
	binary.LittleEndian.PutUint64(l[:], uint64(len(msg))*8)
	p = append(p, l[:]...)

	a, b, c, d := uint32(0x67452301), uint32(0xefcdab89), uint32(0x98badcfe), uint32(0x10325476)
	f := func(x, y, z uint32) uint32 { return (x & y) | (^x & z) }
	g := func(x, y, z uint32) uint32 { return (x & y) | (x & z) | (y & z) }
	h := func(x, y, z uint32) uint32 { return x ^ y ^ z }

	for i := 0; i < len(p); i += 64 {
		var x [16]uint32
		for j := 0; j < 16; j++ {
			x[j] = binary.LittleEndian.Uint32(p[i+j*4:])
		}
		aa, bb, cc, dd := a, b, c, d

		a = rotl32(a+f(b, c, d)+x[0], 3)
		d = rotl32(d+f(a, b, c)+x[1], 7)
		c = rotl32(c+f(d, a, b)+x[2], 11)
		b = rotl32(b+f(c, d, a)+x[3], 19)
		a = rotl32(a+f(b, c, d)+x[4], 3)
		d = rotl32(d+f(a, b, c)+x[5], 7)
		c = rotl32(c+f(d, a, b)+x[6], 11)
		b = rotl32(b+f(c, d, a)+x[7], 19)
		a = rotl32(a+f(b, c, d)+x[8], 3)
		d = rotl32(d+f(a, b, c)+x[9], 7)
		c = rotl32(c+f(d, a, b)+x[10], 11)
		b = rotl32(b+f(c, d, a)+x[11], 19)
		a = rotl32(a+f(b, c, d)+x[12], 3)
		d = rotl32(d+f(a, b, c)+x[13], 7)
		c = rotl32(c+f(d, a, b)+x[14], 11)
		b = rotl32(b+f(c, d, a)+x[15], 19)

		const k2 = uint32(0x5a827999)
		a = rotl32(a+g(b, c, d)+x[0]+k2, 3)
		d = rotl32(d+g(a, b, c)+x[4]+k2, 5)
		c = rotl32(c+g(d, a, b)+x[8]+k2, 9)
		b = rotl32(b+g(c, d, a)+x[12]+k2, 13)
		a = rotl32(a+g(b, c, d)+x[1]+k2, 3)
		d = rotl32(d+g(a, b, c)+x[5]+k2, 5)
		c = rotl32(c+g(d, a, b)+x[9]+k2, 9)
		b = rotl32(b+g(c, d, a)+x[13]+k2, 13)
		a = rotl32(a+g(b, c, d)+x[2]+k2, 3)
		d = rotl32(d+g(a, b, c)+x[6]+k2, 5)
		c = rotl32(c+g(d, a, b)+x[10]+k2, 9)
		b = rotl32(b+g(c, d, a)+x[14]+k2, 13)
		a = rotl32(a+g(b, c, d)+x[3]+k2, 3)
		d = rotl32(d+g(a, b, c)+x[7]+k2, 5)
		c = rotl32(c+g(d, a, b)+x[11]+k2, 9)
		b = rotl32(b+g(c, d, a)+x[15]+k2, 13)

		const k3 = uint32(0x6ed9eba1)
		a = rotl32(a+h(b, c, d)+x[0]+k3, 3)
		d = rotl32(d+h(a, b, c)+x[8]+k3, 9)
		c = rotl32(c+h(d, a, b)+x[4]+k3, 11)
		b = rotl32(b+h(c, d, a)+x[12]+k3, 15)
		a = rotl32(a+h(b, c, d)+x[2]+k3, 3)
		d = rotl32(d+h(a, b, c)+x[10]+k3, 9)
		c = rotl32(c+h(d, a, b)+x[6]+k3, 11)
		b = rotl32(b+h(c, d, a)+x[14]+k3, 15)
		a = rotl32(a+h(b, c, d)+x[1]+k3, 3)
		d = rotl32(d+h(a, b, c)+x[9]+k3, 9)
		c = rotl32(c+h(d, a, b)+x[5]+k3, 11)
		b = rotl32(b+h(c, d, a)+x[13]+k3, 15)
		a = rotl32(a+h(b, c, d)+x[3]+k3, 3)
		d = rotl32(d+h(a, b, c)+x[11]+k3, 9)
		c = rotl32(c+h(d, a, b)+x[7]+k3, 11)
		b = rotl32(b+h(c, d, a)+x[15]+k3, 15)

		a, b, c, d = a+aa, b+bb, c+cc, d+dd
	}

	var out [16]byte
	binary.LittleEndian.PutUint32(out[0:], a)
	binary.LittleEndian.PutUint32(out[4:], b)
	binary.LittleEndian.PutUint32(out[8:], c)
	binary.LittleEndian.PutUint32(out[12:], d)
	return out
}

func hmacMD5(key, data []byte) []byte {
	m := hmac.New(md5.New, key)
	m.Write(data)
	return m.Sum(nil)
}

// ntlmV2ResponseKey is ResponseKeyNT = HMAC_MD5(MD4(UTF16(password)), UTF16(UPPER(user)+domain)).
func ntlmV2ResponseKey(password, user, domain string) []byte {
	nt := md4Sum(utf16le(password))
	return hmacMD5(nt[:], utf16le(strings.ToUpper(user)+domain))
}

type ntlmType3 struct {
	user     string
	domain   string
	ntResp   []byte
	encKey   []byte
	flags    uint32
	proofOK  bool
	sessKey  []byte
	authUser string
}

// parseNTLMType3 extracts the fields needed for session-key derivation from an
// NTLMSSP AUTHENTICATE message (the token may be wrapped in SPNEGO).
func parseNTLMType3(token []byte) (*ntlmType3, error) {
	i := bytes.Index(token, []byte("NTLMSSP\x00"))
	if i < 0 {
		return nil, errors.New("no NTLMSSP message")
	}
	raw := token[i:]
	if len(raw) < 64 || binary.LittleEndian.Uint32(raw[8:]) != 3 {
		return nil, errors.New("not an NTLMSSP type 3 message")
	}
	sec := func(off int) (data []byte, err error) {
		n := int(binary.LittleEndian.Uint16(raw[off:]))
		o := int(binary.LittleEndian.Uint32(raw[off+4:]))
		if o < 0 || n < 0 || o+n > len(raw) {
			return nil, errors.New("bad NTLM security buffer")
		}
		return raw[o : o+n], nil
	}
	t := &ntlmType3{flags: binary.LittleEndian.Uint32(raw[60:])}
	if t.ntResp, _ = sec(20); len(t.ntResp) < 32 {
		return nil, errors.New("missing NTLMv2 response")
	}
	dom, _ := sec(28)
	usr, _ := sec(36)
	t.encKey, _ = sec(52)
	t.domain = decodeUTF16le(dom)
	t.user = decodeUTF16le(usr)
	return t, nil
}

// sessionKey derives the NTLM session key and verifies the client's proof, so
// only the configured share credentials are accepted.
func (t *ntlmType3) sessionKey(password string, challenge []byte) ([]byte, error) {
	respKey := ntlmV2ResponseKey(password, t.user, t.domain)
	// NTProofStr = HMAC_MD5(ResponseKeyNT, ServerChallenge + ClientChallengeBlob).
	proof := hmacMD5(respKey, append(append([]byte{}, challenge...), t.ntResp[16:]...))
	if !hmac.Equal(proof[:16], t.ntResp[:16]) {
		return nil, errors.New("NTLMv2 proof mismatch")
	}
	t.proofOK = true
	// SessionBaseKey = HMAC_MD5(ResponseKeyNT, NTProofStr). For NTLMv2 it is
	// also the RC4 key-exchange key.
	sessBase := hmacMD5(respKey, t.ntResp[:16])
	if t.flags&0x40000000 != 0 && len(t.encKey) == 16 {
		c, err := rc4.NewCipher(sessBase)
		if err != nil {
			return nil, err
		}
		out := make([]byte, 16)
		c.XORKeyStream(out, t.encKey)
		return out, nil
	}
	return sessBase, nil
}
