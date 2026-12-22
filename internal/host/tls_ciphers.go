package host

import (
	"crypto/tls"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// tls_ciphers.go reads OpenSSL's cipher lists ("HIGH:!aNULL:@SECLEVEL=1").
// A list picks from the suites OpenSSL has, so that it means the same here
// and is refused for the same reasons; of what it picks, crypto/tls gets the
// suites it has as well. TLS 1.3's suites have a list of their own.

type opensslCipher struct {
	id                         uint16
	name, version, kx, au, enc string
	bits                       int
	mac                        string
}

// opensslCipherTable is `openssl ciphers -V ALL:COMPLEMENTOFALL`, in
// OpenSSL's order, without TLS 1.3: id, name, first version, key exchange,
// authentication, encryption, bits, digest.
const opensslCipherTable = `
C02C ECDHE-ECDSA-AES256-GCM-SHA384 TLSv1.2 ECDH ECDSA AESGCM 256 AEAD
C030 ECDHE-RSA-AES256-GCM-SHA384 TLSv1.2 ECDH RSA AESGCM 256 AEAD
00A3 DHE-DSS-AES256-GCM-SHA384 TLSv1.2 DH DSS AESGCM 256 AEAD
009F DHE-RSA-AES256-GCM-SHA384 TLSv1.2 DH RSA AESGCM 256 AEAD
CCA9 ECDHE-ECDSA-CHACHA20-POLY1305 TLSv1.2 ECDH ECDSA CHACHA20/POLY1305 256 AEAD
CCA8 ECDHE-RSA-CHACHA20-POLY1305 TLSv1.2 ECDH RSA CHACHA20/POLY1305 256 AEAD
CCAA DHE-RSA-CHACHA20-POLY1305 TLSv1.2 DH RSA CHACHA20/POLY1305 256 AEAD
C0AD ECDHE-ECDSA-AES256-CCM TLSv1.2 ECDH ECDSA AESCCM 256 AEAD
C09F DHE-RSA-AES256-CCM TLSv1.2 DH RSA AESCCM 256 AEAD
C05D ECDHE-ECDSA-ARIA256-GCM-SHA384 TLSv1.2 ECDH ECDSA ARIAGCM 256 AEAD
C061 ECDHE-ARIA256-GCM-SHA384 TLSv1.2 ECDH RSA ARIAGCM 256 AEAD
C057 DHE-DSS-ARIA256-GCM-SHA384 TLSv1.2 DH DSS ARIAGCM 256 AEAD
C053 DHE-RSA-ARIA256-GCM-SHA384 TLSv1.2 DH RSA ARIAGCM 256 AEAD
00A7 ADH-AES256-GCM-SHA384 TLSv1.2 DH None AESGCM 256 AEAD
C02B ECDHE-ECDSA-AES128-GCM-SHA256 TLSv1.2 ECDH ECDSA AESGCM 128 AEAD
C02F ECDHE-RSA-AES128-GCM-SHA256 TLSv1.2 ECDH RSA AESGCM 128 AEAD
00A2 DHE-DSS-AES128-GCM-SHA256 TLSv1.2 DH DSS AESGCM 128 AEAD
009E DHE-RSA-AES128-GCM-SHA256 TLSv1.2 DH RSA AESGCM 128 AEAD
C0AC ECDHE-ECDSA-AES128-CCM TLSv1.2 ECDH ECDSA AESCCM 128 AEAD
C09E DHE-RSA-AES128-CCM TLSv1.2 DH RSA AESCCM 128 AEAD
C05C ECDHE-ECDSA-ARIA128-GCM-SHA256 TLSv1.2 ECDH ECDSA ARIAGCM 128 AEAD
C060 ECDHE-ARIA128-GCM-SHA256 TLSv1.2 ECDH RSA ARIAGCM 128 AEAD
C056 DHE-DSS-ARIA128-GCM-SHA256 TLSv1.2 DH DSS ARIAGCM 128 AEAD
C052 DHE-RSA-ARIA128-GCM-SHA256 TLSv1.2 DH RSA ARIAGCM 128 AEAD
00A6 ADH-AES128-GCM-SHA256 TLSv1.2 DH None AESGCM 128 AEAD
C0AF ECDHE-ECDSA-AES256-CCM8 TLSv1.2 ECDH ECDSA AESCCM8 256 AEAD
C0AE ECDHE-ECDSA-AES128-CCM8 TLSv1.2 ECDH ECDSA AESCCM8 128 AEAD
C0A3 DHE-RSA-AES256-CCM8 TLSv1.2 DH RSA AESCCM8 256 AEAD
C0A2 DHE-RSA-AES128-CCM8 TLSv1.2 DH RSA AESCCM8 128 AEAD
C024 ECDHE-ECDSA-AES256-SHA384 TLSv1.2 ECDH ECDSA AES 256 SHA384
C028 ECDHE-RSA-AES256-SHA384 TLSv1.2 ECDH RSA AES 256 SHA384
006B DHE-RSA-AES256-SHA256 TLSv1.2 DH RSA AES 256 SHA256
006A DHE-DSS-AES256-SHA256 TLSv1.2 DH DSS AES 256 SHA256
C073 ECDHE-ECDSA-CAMELLIA256-SHA384 TLSv1.2 ECDH ECDSA Camellia 256 SHA384
C077 ECDHE-RSA-CAMELLIA256-SHA384 TLSv1.2 ECDH RSA Camellia 256 SHA384
00C4 DHE-RSA-CAMELLIA256-SHA256 TLSv1.2 DH RSA Camellia 256 SHA256
00C3 DHE-DSS-CAMELLIA256-SHA256 TLSv1.2 DH DSS Camellia 256 SHA256
006D ADH-AES256-SHA256 TLSv1.2 DH None AES 256 SHA256
00C5 ADH-CAMELLIA256-SHA256 TLSv1.2 DH None Camellia 256 SHA256
C023 ECDHE-ECDSA-AES128-SHA256 TLSv1.2 ECDH ECDSA AES 128 SHA256
C027 ECDHE-RSA-AES128-SHA256 TLSv1.2 ECDH RSA AES 128 SHA256
0067 DHE-RSA-AES128-SHA256 TLSv1.2 DH RSA AES 128 SHA256
0040 DHE-DSS-AES128-SHA256 TLSv1.2 DH DSS AES 128 SHA256
C072 ECDHE-ECDSA-CAMELLIA128-SHA256 TLSv1.2 ECDH ECDSA Camellia 128 SHA256
C076 ECDHE-RSA-CAMELLIA128-SHA256 TLSv1.2 ECDH RSA Camellia 128 SHA256
00BE DHE-RSA-CAMELLIA128-SHA256 TLSv1.2 DH RSA Camellia 128 SHA256
00BD DHE-DSS-CAMELLIA128-SHA256 TLSv1.2 DH DSS Camellia 128 SHA256
006C ADH-AES128-SHA256 TLSv1.2 DH None AES 128 SHA256
00BF ADH-CAMELLIA128-SHA256 TLSv1.2 DH None Camellia 128 SHA256
C00A ECDHE-ECDSA-AES256-SHA TLSv1 ECDH ECDSA AES 256 SHA1
C014 ECDHE-RSA-AES256-SHA TLSv1 ECDH RSA AES 256 SHA1
0039 DHE-RSA-AES256-SHA SSLv3 DH RSA AES 256 SHA1
0038 DHE-DSS-AES256-SHA SSLv3 DH DSS AES 256 SHA1
0088 DHE-RSA-CAMELLIA256-SHA SSLv3 DH RSA Camellia 256 SHA1
0087 DHE-DSS-CAMELLIA256-SHA SSLv3 DH DSS Camellia 256 SHA1
C019 AECDH-AES256-SHA TLSv1 ECDH None AES 256 SHA1
003A ADH-AES256-SHA SSLv3 DH None AES 256 SHA1
0089 ADH-CAMELLIA256-SHA SSLv3 DH None Camellia 256 SHA1
C009 ECDHE-ECDSA-AES128-SHA TLSv1 ECDH ECDSA AES 128 SHA1
C013 ECDHE-RSA-AES128-SHA TLSv1 ECDH RSA AES 128 SHA1
0033 DHE-RSA-AES128-SHA SSLv3 DH RSA AES 128 SHA1
0032 DHE-DSS-AES128-SHA SSLv3 DH DSS AES 128 SHA1
0045 DHE-RSA-CAMELLIA128-SHA SSLv3 DH RSA Camellia 128 SHA1
0044 DHE-DSS-CAMELLIA128-SHA SSLv3 DH DSS Camellia 128 SHA1
C018 AECDH-AES128-SHA TLSv1 ECDH None AES 128 SHA1
0034 ADH-AES128-SHA SSLv3 DH None AES 128 SHA1
0046 ADH-CAMELLIA128-SHA SSLv3 DH None Camellia 128 SHA1
00AD RSA-PSK-AES256-GCM-SHA384 TLSv1.2 RSAPSK RSA AESGCM 256 AEAD
00AB DHE-PSK-AES256-GCM-SHA384 TLSv1.2 DHEPSK PSK AESGCM 256 AEAD
CCAE RSA-PSK-CHACHA20-POLY1305 TLSv1.2 RSAPSK RSA CHACHA20/POLY1305 256 AEAD
CCAD DHE-PSK-CHACHA20-POLY1305 TLSv1.2 DHEPSK PSK CHACHA20/POLY1305 256 AEAD
CCAC ECDHE-PSK-CHACHA20-POLY1305 TLSv1.2 ECDHEPSK PSK CHACHA20/POLY1305 256 AEAD
C0A7 DHE-PSK-AES256-CCM TLSv1.2 DHEPSK PSK AESCCM 256 AEAD
C06F RSA-PSK-ARIA256-GCM-SHA384 TLSv1.2 RSAPSK RSA ARIAGCM 256 AEAD
C06D DHE-PSK-ARIA256-GCM-SHA384 TLSv1.2 DHEPSK PSK ARIAGCM 256 AEAD
009D AES256-GCM-SHA384 TLSv1.2 RSA RSA AESGCM 256 AEAD
C09D AES256-CCM TLSv1.2 RSA RSA AESCCM 256 AEAD
C051 ARIA256-GCM-SHA384 TLSv1.2 RSA RSA ARIAGCM 256 AEAD
00A9 PSK-AES256-GCM-SHA384 TLSv1.2 PSK PSK AESGCM 256 AEAD
CCAB PSK-CHACHA20-POLY1305 TLSv1.2 PSK PSK CHACHA20/POLY1305 256 AEAD
C0A5 PSK-AES256-CCM TLSv1.2 PSK PSK AESCCM 256 AEAD
C06B PSK-ARIA256-GCM-SHA384 TLSv1.2 PSK PSK ARIAGCM 256 AEAD
00AC RSA-PSK-AES128-GCM-SHA256 TLSv1.2 RSAPSK RSA AESGCM 128 AEAD
00AA DHE-PSK-AES128-GCM-SHA256 TLSv1.2 DHEPSK PSK AESGCM 128 AEAD
C0A6 DHE-PSK-AES128-CCM TLSv1.2 DHEPSK PSK AESCCM 128 AEAD
C06E RSA-PSK-ARIA128-GCM-SHA256 TLSv1.2 RSAPSK RSA ARIAGCM 128 AEAD
C06C DHE-PSK-ARIA128-GCM-SHA256 TLSv1.2 DHEPSK PSK ARIAGCM 128 AEAD
009C AES128-GCM-SHA256 TLSv1.2 RSA RSA AESGCM 128 AEAD
C09C AES128-CCM TLSv1.2 RSA RSA AESCCM 128 AEAD
C050 ARIA128-GCM-SHA256 TLSv1.2 RSA RSA ARIAGCM 128 AEAD
00A8 PSK-AES128-GCM-SHA256 TLSv1.2 PSK PSK AESGCM 128 AEAD
C0A4 PSK-AES128-CCM TLSv1.2 PSK PSK AESCCM 128 AEAD
C06A PSK-ARIA128-GCM-SHA256 TLSv1.2 PSK PSK ARIAGCM 128 AEAD
C0AB DHE-PSK-AES256-CCM8 TLSv1.2 DHEPSK PSK AESCCM8 256 AEAD
C0AA DHE-PSK-AES128-CCM8 TLSv1.2 DHEPSK PSK AESCCM8 128 AEAD
C0A1 AES256-CCM8 TLSv1.2 RSA RSA AESCCM8 256 AEAD
C0A0 AES128-CCM8 TLSv1.2 RSA RSA AESCCM8 128 AEAD
C0A9 PSK-AES256-CCM8 TLSv1.2 PSK PSK AESCCM8 256 AEAD
C0A8 PSK-AES128-CCM8 TLSv1.2 PSK PSK AESCCM8 128 AEAD
003D AES256-SHA256 TLSv1.2 RSA RSA AES 256 SHA256
00C0 CAMELLIA256-SHA256 TLSv1.2 RSA RSA Camellia 256 SHA256
003C AES128-SHA256 TLSv1.2 RSA RSA AES 128 SHA256
00BA CAMELLIA128-SHA256 TLSv1.2 RSA RSA Camellia 128 SHA256
C038 ECDHE-PSK-AES256-CBC-SHA384 TLSv1 ECDHEPSK PSK AES 256 SHA384
C036 ECDHE-PSK-AES256-CBC-SHA TLSv1 ECDHEPSK PSK AES 256 SHA1
C022 SRP-DSS-AES-256-CBC-SHA SSLv3 SRP DSS AES 256 SHA1
C021 SRP-RSA-AES-256-CBC-SHA SSLv3 SRP RSA AES 256 SHA1
C020 SRP-AES-256-CBC-SHA SSLv3 SRP SRP AES 256 SHA1
00B7 RSA-PSK-AES256-CBC-SHA384 TLSv1 RSAPSK RSA AES 256 SHA384
00B3 DHE-PSK-AES256-CBC-SHA384 TLSv1 DHEPSK PSK AES 256 SHA384
0095 RSA-PSK-AES256-CBC-SHA SSLv3 RSAPSK RSA AES 256 SHA1
0091 DHE-PSK-AES256-CBC-SHA SSLv3 DHEPSK PSK AES 256 SHA1
C09B ECDHE-PSK-CAMELLIA256-SHA384 TLSv1 ECDHEPSK PSK Camellia 256 SHA384
C099 RSA-PSK-CAMELLIA256-SHA384 TLSv1 RSAPSK RSA Camellia 256 SHA384
C097 DHE-PSK-CAMELLIA256-SHA384 TLSv1 DHEPSK PSK Camellia 256 SHA384
0035 AES256-SHA SSLv3 RSA RSA AES 256 SHA1
0084 CAMELLIA256-SHA SSLv3 RSA RSA Camellia 256 SHA1
00AF PSK-AES256-CBC-SHA384 TLSv1 PSK PSK AES 256 SHA384
008D PSK-AES256-CBC-SHA SSLv3 PSK PSK AES 256 SHA1
C095 PSK-CAMELLIA256-SHA384 TLSv1 PSK PSK Camellia 256 SHA384
C037 ECDHE-PSK-AES128-CBC-SHA256 TLSv1 ECDHEPSK PSK AES 128 SHA256
C035 ECDHE-PSK-AES128-CBC-SHA TLSv1 ECDHEPSK PSK AES 128 SHA1
C01F SRP-DSS-AES-128-CBC-SHA SSLv3 SRP DSS AES 128 SHA1
C01E SRP-RSA-AES-128-CBC-SHA SSLv3 SRP RSA AES 128 SHA1
C01D SRP-AES-128-CBC-SHA SSLv3 SRP SRP AES 128 SHA1
00B6 RSA-PSK-AES128-CBC-SHA256 TLSv1 RSAPSK RSA AES 128 SHA256
00B2 DHE-PSK-AES128-CBC-SHA256 TLSv1 DHEPSK PSK AES 128 SHA256
0094 RSA-PSK-AES128-CBC-SHA SSLv3 RSAPSK RSA AES 128 SHA1
0090 DHE-PSK-AES128-CBC-SHA SSLv3 DHEPSK PSK AES 128 SHA1
C09A ECDHE-PSK-CAMELLIA128-SHA256 TLSv1 ECDHEPSK PSK Camellia 128 SHA256
C098 RSA-PSK-CAMELLIA128-SHA256 TLSv1 RSAPSK RSA Camellia 128 SHA256
C096 DHE-PSK-CAMELLIA128-SHA256 TLSv1 DHEPSK PSK Camellia 128 SHA256
002F AES128-SHA SSLv3 RSA RSA AES 128 SHA1
0041 CAMELLIA128-SHA SSLv3 RSA RSA Camellia 128 SHA1
00AE PSK-AES128-CBC-SHA256 TLSv1 PSK PSK AES 128 SHA256
008C PSK-AES128-CBC-SHA SSLv3 PSK PSK AES 128 SHA1
C094 PSK-CAMELLIA128-SHA256 TLSv1 PSK PSK Camellia 128 SHA256
C006 ECDHE-ECDSA-NULL-SHA TLSv1 ECDH ECDSA None 0 SHA1
C010 ECDHE-RSA-NULL-SHA TLSv1 ECDH RSA None 0 SHA1
C015 AECDH-NULL-SHA TLSv1 ECDH None None 0 SHA1
003B NULL-SHA256 TLSv1.2 RSA RSA None 0 SHA256
C03B ECDHE-PSK-NULL-SHA384 TLSv1 ECDHEPSK PSK None 0 SHA384
C03A ECDHE-PSK-NULL-SHA256 TLSv1 ECDHEPSK PSK None 0 SHA256
C039 ECDHE-PSK-NULL-SHA TLSv1 ECDHEPSK PSK None 0 SHA1
00B9 RSA-PSK-NULL-SHA384 TLSv1 RSAPSK RSA None 0 SHA384
00B8 RSA-PSK-NULL-SHA256 TLSv1 RSAPSK RSA None 0 SHA256
00B5 DHE-PSK-NULL-SHA384 TLSv1 DHEPSK PSK None 0 SHA384
00B4 DHE-PSK-NULL-SHA256 TLSv1 DHEPSK PSK None 0 SHA256
002E RSA-PSK-NULL-SHA SSLv3 RSAPSK RSA None 0 SHA1
002D DHE-PSK-NULL-SHA SSLv3 DHEPSK PSK None 0 SHA1
0002 NULL-SHA SSLv3 RSA RSA None 0 SHA1
0001 NULL-MD5 SSLv3 RSA RSA None 0 MD5
00B1 PSK-NULL-SHA384 TLSv1 PSK PSK None 0 SHA384
00B0 PSK-NULL-SHA256 TLSv1 PSK PSK None 0 SHA256
002C PSK-NULL-SHA SSLv3 PSK PSK None 0 SHA1
`

var opensslCiphers = sync.OnceValue(func() []*opensslCipher {
	var out []*opensslCipher
	for _, line := range strings.Split(strings.TrimSpace(opensslCipherTable), "\n") {
		f := strings.Fields(line)
		id, _ := strconv.ParseUint(f[0], 16, 16)
		bits, _ := strconv.Atoi(f[6])
		out = append(out, &opensslCipher{id: uint16(id), name: f[1], version: f[2], kx: f[3], au: f[4], enc: f[5], bits: bits, mac: f[7]})
	}
	return out
})

// goCipherSuites are the suites crypto/tls has, TLS 1.3's included.
var goCipherSuites = sync.OnceValue(func() map[uint16]bool {
	out := map[uint16]bool{}
	for _, cs := range append(tls.CipherSuites(), tls.InsecureCipherSuites()...) {
		out[cs.ID] = true
	}
	return out
})

// is reports whether c is one of the suites that name, a word of
// the cipher list language, stands for.
func (c *opensslCipher) is(name string) bool {
	if name == c.name {
		return true
	}
	psk := strings.HasSuffix(c.kx, "PSK")
	aes := strings.HasPrefix(c.enc, "AES")
	switch name {
	case "ALL":
		return c.enc != "None"
	case "COMPLEMENTOFALL", "eNULL", "NULL":
		return c.enc == "None"
	case "COMPLEMENTOFDEFAULT":
		return c.au == "None"
	case "kRSA":
		return c.kx == "RSA"
	case "RSA":
		return c.kx == "RSA" && c.au == "RSA"
	case "kDHE", "kEDH", "DH":
		return c.kx == "DH"
	case "DHE", "EDH":
		return c.kx == "DH" && c.au != "None"
	case "ADH":
		return c.kx == "DH" && c.au == "None"
	case "kECDHE", "kEECDH", "ECDH":
		return c.kx == "ECDH"
	case "ECDHE", "EECDH":
		return c.kx == "ECDH" && c.au != "None"
	case "AECDH":
		return c.kx == "ECDH" && c.au == "None"
	case "PSK":
		return psk
	case "kPSK", "kRSAPSK", "kDHEPSK", "kECDHEPSK":
		return c.kx == name[1:]
	case "kSRP", "SRP":
		return c.kx == "SRP"
	case "aRSA":
		return c.au == "RSA"
	case "aDSS", "DSS":
		return c.au == "DSS"
	case "aECDSA", "ECDSA":
		return c.au == "ECDSA"
	case "aNULL":
		return c.au == "None"
	case "aPSK":
		return c.au == "PSK"
	case "aSRP":
		return c.au == "SRP"
	case "AES":
		return aes
	case "AES128":
		return aes && c.bits == 128
	case "AES256":
		return aes && c.bits == 256
	case "AESGCM", "AESCCM8":
		return c.enc == name
	case "AESCCM":
		return strings.HasPrefix(c.enc, name)
	case "CHACHA20":
		return strings.HasPrefix(c.enc, name)
	case "CAMELLIA":
		return c.enc == "Camellia"
	case "CAMELLIA128":
		return c.enc == "Camellia" && c.bits == 128
	case "CAMELLIA256":
		return c.enc == "Camellia" && c.bits == 256
	case "ARIA", "ARIAGCM":
		return c.enc == "ARIAGCM"
	case "ARIA128":
		return c.enc == "ARIAGCM" && c.bits == 128
	case "ARIA256":
		return c.enc == "ARIAGCM" && c.bits == 256
	case "MD5", "SHA1", "SHA256", "SHA384":
		return c.mac == name
	case "SHA":
		return c.mac == "SHA1"
	case "SSLv3", "TLSv1", "TLSv1.2":
		return c.version == name
	case "TLSv1.0":
		return c.version == "TLSv1"
	case "HIGH":
		return c.bits >= 128 && c.enc != "AESCCM8"
	case "MEDIUM":
		return c.enc == "AESCCM8"
	}
	return false
}

// cipherList is what a cipher list says. An empty list is an error of the
// caller's.
type cipherList struct {
	ciphers  []*opensslCipher
	secLevel int  // -1 if the list does not set it
	invalid  bool // has an unknown @command
}

func parseCipherList(list string) cipherList {
	res := cipherList{secLevel: -1}
	for _, s := range []struct{ name, list string }{
		{"SUITEB128ONLY", "ECDHE-ECDSA-AES128-GCM-SHA256"},
		{"SUITEB128C2", "ECDHE-ECDSA-AES128-GCM-SHA256"},
		{"SUITEB192", "ECDHE-ECDSA-AES256-GCM-SHA384"},
		{"SUITEB128", "ECDHE-ECDSA-AES128-GCM-SHA256:ECDHE-ECDSA-AES256-GCM-SHA384"},
	} {
		if strings.HasPrefix(list, s.name) {
			list = s.list
			break
		}
	}
	// "DEFAULT" is only a word at the start.
	if rest, ok := strings.CutPrefix(list, "DEFAULT"); ok {
		list = "ALL:!COMPLEMENTOFDEFAULT:!eNULL" + rest
	}
	// rest has the suites the list may still pick, on those it has picked.
	rest := append([]*opensslCipher(nil), opensslCiphers()...)
	var on []*opensslCipher
	isSep := func(c byte) bool { return strings.IndexByte(": ;,", c) >= 0 }
	isWord := func(c byte) bool {
		return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("-.=_", c) >= 0
	}
	for i := 0; i < len(list); {
		op := byte(0)
		switch list[i] {
		case '-', '+', '!', '@':
			op = list[i]
			i++
		}
		if i < len(list) && isSep(list[i]) {
			i++
			continue
		}
		// one or more words that must all hold
		var words []string
		for {
			start := i
			for i < len(list) && isWord(list[i]) {
				i++
			}
			if start == i {
				break
			}
			words = append(words, list[start:i])
			if op == '@' || i >= len(list) || list[i] != '+' {
				break
			}
			i++
		}
		if len(words) == 0 {
			res.invalid = true
			return res
		}
		if op == '@' {
			level, isLevel := strings.CutPrefix(words[0], "SECLEVEL=")
			switch {
			case words[0] == "STRENGTH":
				sortByStrength(on)
			case isLevel && len(level) == 1 && level[0] >= '0' && level[0] <= '5':
				res.secLevel = int(level[0] - '0')
			default:
				res.invalid = true
				return res
			}
			continue
		}
		match := func(c *opensslCipher) bool {
			for _, w := range words {
				if !c.is(w) {
					return false
				}
			}
			return true
		}
		switch op {
		case 0:
			var add []*opensslCipher
			add, rest = splitCiphers(rest, match)
			on = append(on, add...)
		case '-':
			var del []*opensslCipher
			del, on = splitCiphers(on, match)
			rest = append(del, rest...)
		case '+':
			moved, kept := splitCiphers(on, match)
			on = append(kept, moved...)
		case '!':
			_, on = splitCiphers(on, match)
			_, rest = splitCiphers(rest, match)
		}
	}
	res.ciphers = on
	return res
}

func splitCiphers(list []*opensslCipher, match func(*opensslCipher) bool) (yes, no []*opensslCipher) {
	for _, c := range list {
		if match(c) {
			yes = append(yes, c)
		} else {
			no = append(no, c)
		}
	}
	return yes, no
}

func sortByStrength(list []*opensslCipher) {
	slices.SortStableFunc(list, func(a, b *opensslCipher) int { return b.bits - a.bits })
}
