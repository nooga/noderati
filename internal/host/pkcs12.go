package host

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/des"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/sha1"
	"crypto/subtle"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"errors"
	"hash"
	"unicode/utf16"
	"unicode/utf8"
)

// pkcs12.go reads PFX (PKCS #12, RFC 7292) files: a key, its certificate and
// others. golang.org/x/crypto/pkcs12 reads neither AES-encrypted ones, which
// is what OpenSSL 3 writes, nor more than one certificate. As in OpenSSL 3
// without its legacy provider RC2 and RC4 are refused.

var (
	oidPBESHA1DES3 = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 12, 1, 3}
	oidPBESHA1DES2 = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 12, 1, 4}
	oidPBMAC1      = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 5, 14}

	oidP7Data          = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 1}
	oidP7EncryptedData = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 6}

	oidKeyBag          = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 12, 10, 1, 1}
	oidShroudedKeyBag  = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 12, 10, 1, 2}
	oidCertBag         = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 12, 10, 1, 3}
	oidSafeContentsBag = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 12, 10, 1, 6}
	oidX509CertBag     = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 22, 1}
)

// The texts are OpenSSL's.
var (
	errP12Short       = errors.New("not enough data")
	errP12Malformed   = errors.New("wrong tag")
	errP12MAC         = errors.New("mac verify failure")
	errP12Decrypt     = errors.New("bad decrypt")
	errP12Unsupported = errors.New("unsupported")
)

// A RawValue is the [0] around the content; its Bytes are the content.
type p12ContentInfo struct {
	Type    asn1.ObjectIdentifier
	Content asn1.RawValue `asn1:"tag:0,explicit,optional"`
}

type p12MacData struct {
	Mac struct {
		Algo   pkix.AlgorithmIdentifier
		Digest []byte
	}
	Salt       []byte
	Iterations int `asn1:"optional,default:1"`
}

type p12PFX struct {
	Version  int
	AuthSafe p12ContentInfo
	MacData  p12MacData `asn1:"optional"`
}

type p12EncryptedData struct {
	Version int
	Info    struct {
		Type    asn1.ObjectIdentifier
		Algo    pkix.AlgorithmIdentifier
		Content []byte `asn1:"tag:0,optional"`
	}
}

type p12Bag struct {
	ID         asn1.ObjectIdentifier
	Value      asn1.RawValue `asn1:"tag:0,explicit"`
	Attributes asn1.RawValue `asn1:"set,optional"`
}

type p12Contents struct {
	key   *asymKey
	certs []*x509.Certificate // the key's own first, if there is a key
	match bool                // certs[0] is the key's
}

// parsePKCS12 opens a PFX file; pass is nil if there is no passphrase.
func parsePKCS12(data, pass []byte) (*p12Contents, error) {
	var pfx p12PFX
	if _, err := asn1.Unmarshal(data, &pfx); err != nil {
		if derTruncated(data) {
			return nil, errP12Short
		}
		return nil, errP12Malformed
	}
	var safe []byte
	if !pfx.AuthSafe.Type.Equal(oidP7Data) || p12Unmarshal(pfx.AuthSafe.Content.Bytes, &safe) != nil {
		return nil, errP12Malformed
	}
	pw := p12Password{raw: pass, bmp: bmpPassword(pass)}
	if len(pfx.MacData.Mac.Algo.Algorithm) > 0 {
		ok, err := pfx.MacData.verify(safe, pw)
		if err == nil && !ok && len(pass) == 0 {
			// No passphrase and an empty one are not the same to the key
			// derivation, and files are made with either.
			pw.bmp = nil
			ok, err = pfx.MacData.verify(safe, pw)
		}
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, errP12MAC
		}
	}
	var infos []p12ContentInfo
	if p12Unmarshal(safe, &infos) != nil {
		return nil, errP12Malformed
	}
	out := &p12Contents{}
	for _, info := range infos {
		var bags []byte
		switch {
		case info.Type.Equal(oidP7Data):
			if p12Unmarshal(info.Content.Bytes, &bags) != nil {
				return nil, errP12Malformed
			}
		case info.Type.Equal(oidP7EncryptedData):
			var enc p12EncryptedData
			if p12Unmarshal(info.Content.Bytes, &enc) != nil {
				return nil, errP12Malformed
			}
			var err error
			if bags, err = decryptPBE(enc.Info.Algo, enc.Info.Content, pw); err != nil {
				return nil, p12Err(err)
			}
		default:
			continue
		}
		if err := out.addBags(bags, pw, 0); err != nil {
			return nil, err
		}
	}
	if out.key != nil {
		spki := out.key.public().spkiDER()
		for i, c := range out.certs {
			if bytes.Equal(c.RawSubjectPublicKeyInfo, spki) {
				copy(out.certs[1:i+1], out.certs[:i])
				out.certs[0], out.match = c, true
				break
			}
		}
	}
	return out, nil
}

func (out *p12Contents) addBags(der []byte, pw p12Password, depth int) error {
	var bags []p12Bag
	if p12Unmarshal(der, &bags) != nil || depth > 8 {
		return errP12Malformed
	}
	for _, b := range bags {
		switch {
		case b.ID.Equal(oidKeyBag), b.ID.Equal(oidShroudedKeyBag):
			if out.key != nil {
				continue
			}
			plain := b.Value.Bytes
			if b.ID.Equal(oidShroudedKeyBag) {
				var e encryptedPKCS8
				if p12Unmarshal(b.Value.Bytes, &e) != nil {
					return errP12Malformed
				}
				var err error
				if plain, err = decryptPBE(e.Algo, e.Data, pw); err != nil {
					return p12Err(err)
				}
			}
			var seq asn1.RawValue
			if p12Unmarshal(plain, &seq) != nil || seq.Tag != asn1.TagSequence {
				return errP12Malformed // decrypted with the wrong passphrase
			}
			k, err := parsePKCS8(plain)
			if err != nil {
				return errP12Unsupported
			}
			out.key = k
		case b.ID.Equal(oidCertBag):
			var c struct {
				ID   asn1.ObjectIdentifier
				Data []byte `asn1:"tag:0,explicit"`
			}
			if p12Unmarshal(b.Value.Bytes, &c) != nil {
				return errP12Malformed
			}
			if !c.ID.Equal(oidX509CertBag) {
				continue
			}
			cert, err := x509.ParseCertificate(c.Data)
			if err != nil {
				return errP12Malformed
			}
			out.certs = append(out.certs, cert)
		case b.ID.Equal(oidSafeContentsBag):
			if err := out.addBags(b.Value.Bytes, pw, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

func p12Err(err error) error {
	switch err {
	case errBadDecrypt:
		return errP12Decrypt
	case errDecoderUnsupported:
		return errP12Unsupported
	}
	return err
}

func (m *p12MacData) verify(data []byte, pw p12Password) (bool, error) {
	algo := m.Mac.Algo
	var key []byte
	var newHash func() hash.Hash
	if algo.Algorithm.Equal(oidPBMAC1) {
		var p pbes2Params // the same, with a MAC for the cipher
		if p12Unmarshal(algo.Parameters.FullBytes, &p) != nil {
			return false, errP12Malformed
		}
		kp, prf, err := pbkdf2ParamsOf(p.KDF)
		if err != nil {
			return false, errP12Unsupported
		}
		if newHash = hashOfPRF(p.Enc.Algorithm); newHash == nil || kp.KeyLength < 20 || kp.KeyLength > 1024 {
			return false, errP12Unsupported
		}
		if key, err = pbkdf2.Key(prf, string(pw.raw), kp.Salt, kp.Iterations, kp.KeyLength); err != nil {
			return false, errP12Unsupported
		}
	} else {
		name := ""
		for n, oid := range digestOIDs {
			if oid.Equal(algo.Algorithm) {
				name = n
			}
		}
		if name == "" {
			return false, errP12Unsupported
		}
		newHash = digestTable[name].newHash
		key = pkcs12KDF(newHash, pw.bmp, m.Salt, m.Iterations, 3, newHash().Size())
	}
	h := hmac.New(newHash, key)
	h.Write(data)
	return subtle.ConstantTimeCompare(h.Sum(nil), m.Mac.Digest) == 1, nil
}

var digestOIDs = map[string]asn1.ObjectIdentifier{
	"sha1":   {1, 3, 14, 3, 2, 26},
	"sha224": {2, 16, 840, 1, 101, 3, 4, 2, 4},
	"sha256": {2, 16, 840, 1, 101, 3, 4, 2, 1},
	"sha384": {2, 16, 840, 1, 101, 3, 4, 2, 2},
	"sha512": {2, 16, 840, 1, 101, 3, 4, 2, 3},
}

// p12Password is a passphrase as PBKDF2 takes it, and as PKCS #12's own key
// derivation does.
type p12Password struct{ raw, bmp []byte }

// bmpPassword encodes a passphrase as UTF-16, with a zero at the end. One
// that is not UTF-8 is taken for Latin-1, as in OpenSSL.
func bmpPassword(pass []byte) []byte {
	var units []uint16
	if utf8.Valid(pass) {
		units = utf16.Encode([]rune(string(pass)))
	} else {
		for _, b := range pass {
			units = append(units, uint16(b))
		}
	}
	out := make([]byte, 0, 2*len(units)+2)
	for _, u := range units {
		out = append(out, byte(u>>8), byte(u))
	}
	return append(out, 0, 0)
}

// pkcs12KDF is the key derivation of RFC 7292, appendix B.2: id is 1 for a
// key, 2 for an IV and 3 for a MAC key.
func pkcs12KDF(newHash func() hash.Hash, pass, salt []byte, iterations int, id byte, size int) []byte {
	h := newHash()
	v := h.BlockSize()
	fill := func(b []byte) []byte {
		if len(b) == 0 {
			return nil
		}
		n := (len(b) + v - 1) / v * v
		return bytes.Repeat(b, n/len(b)+1)[:n]
	}
	d := bytes.Repeat([]byte{id}, v)
	in := append(fill(salt), fill(pass)...)
	var out []byte
	for {
		h.Reset()
		h.Write(d)
		h.Write(in)
		a := h.Sum(nil)
		for i := 1; i < iterations; i++ {
			h.Reset()
			h.Write(a)
			a = h.Sum(a[:0])
		}
		out = append(out, a...)
		if len(out) >= size {
			return out[:size]
		}
		b := bytes.Repeat(a, v/len(a)+1)[:v]
		for j := 0; j < len(in); j += v {
			carry := 1 // each block of in becomes itself + b + 1
			for k := v - 1; k >= 0; k-- {
				carry += int(in[j+k]) + int(b[k])
				in[j+k] = byte(carry)
				carry >>= 8
			}
		}
	}
}

// decryptPBE decrypts what a passphrase protects, in the two schemes OpenSSL
// has without its legacy provider.
func decryptPBE(algo pkix.AlgorithmIdentifier, data []byte, pw p12Password) ([]byte, error) {
	var block cipher.Block
	var iv []byte
	switch {
	case algo.Algorithm.Equal(oidPBESHA1DES3), algo.Algorithm.Equal(oidPBESHA1DES2):
		var p struct {
			Salt       []byte
			Iterations int
		}
		if p12Unmarshal(algo.Parameters.FullBytes, &p) != nil {
			return nil, errDecoderUnsupported
		}
		size := 24
		if algo.Algorithm.Equal(oidPBESHA1DES2) {
			size = 16
		}
		key := pkcs12KDF(sha1.New, pw.bmp, p.Salt, p.Iterations, 1, size)
		iv = pkcs12KDF(sha1.New, pw.bmp, p.Salt, p.Iterations, 2, des.BlockSize)
		block, _ = des.NewTripleDESCipher(append(key, key...)[:24])
	case algo.Algorithm.Equal(oidPBES2):
		var p pbes2Params
		if p12Unmarshal(algo.Parameters.FullBytes, &p) != nil {
			return nil, errDecoderUnsupported
		}
		kp, prf, err := pbkdf2ParamsOf(p.KDF)
		if err != nil {
			return nil, err
		}
		if p12Unmarshal(p.Enc.Parameters.FullBytes, &iv) != nil {
			return nil, errDecoderUnsupported
		}
		for _, s := range pbeCiphers {
			if !s.oid.Equal(p.Enc.Algorithm) {
				continue
			}
			key, err := pbkdf2.Key(prf, string(pw.raw), kp.Salt, kp.Iterations, s.keyLen)
			if err != nil {
				return nil, err
			}
			if s.des {
				block, _ = des.NewTripleDESCipher(key)
			} else {
				block, _ = aes.NewCipher(key)
			}
		}
	}
	if block == nil || len(iv) != block.BlockSize() {
		return nil, errDecoderUnsupported
	}
	out, ok := cbcDecrypt(block, iv, data)
	if !ok {
		return nil, errBadDecrypt
	}
	return out, nil
}

func pbkdf2ParamsOf(kdf pkix.AlgorithmIdentifier) (kp pbkdf2Params, prf func() hash.Hash, err error) {
	if !kdf.Algorithm.Equal(oidPBKDF2) || p12Unmarshal(kdf.Parameters.FullBytes, &kp) != nil {
		return kp, nil, errDecoderUnsupported
	}
	if len(kp.PRF.Algorithm) == 0 {
		return kp, sha1.New, nil
	}
	if prf = hashOfPRF(kp.PRF.Algorithm); prf == nil {
		return kp, nil, errDecoderUnsupported
	}
	return kp, prf, nil
}

func hashOfPRF(oid asn1.ObjectIdentifier) func() hash.Hash {
	for name, o := range prfOIDs {
		if o.Equal(oid) {
			return digestTable[name].newHash
		}
	}
	return nil
}

func p12Unmarshal(der []byte, v any) error {
	rest, err := asn1.Unmarshal(der, v)
	if err == nil && len(rest) != 0 {
		err = errP12Malformed
	}
	return err
}

// derTruncated reports whether der ends before its first element does.
func derTruncated(der []byte) bool {
	if len(der) < 2 {
		return true
	}
	n, header := int(der[1]), 2
	if n > 0x80 {
		header += n & 0x7f
		if n&0x7f > 4 || len(der) < header {
			return n&0x7f <= 4
		}
		n = 0
		for _, b := range der[2:header] {
			n = n<<8 | int(b)
		}
	}
	return len(der)-header < n
}
