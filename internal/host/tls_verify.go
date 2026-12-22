package host

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"errors"
	"slices"
	"time"
)

// verifyErrors are OpenSSL's words for the results of verifying a chain.
var verifyErrors = map[string]string{
	"UNABLE_TO_GET_ISSUER_CERT":         "unable to get issuer certificate",
	"UNABLE_TO_GET_CRL":                 "unable to get certificate CRL",
	"CERT_SIGNATURE_FAILURE":            "certificate signature failure",
	"CRL_SIGNATURE_FAILURE":             "CRL signature failure",
	"CERT_NOT_YET_VALID":                "certificate is not yet valid",
	"CERT_HAS_EXPIRED":                  "certificate has expired",
	"CRL_NOT_YET_VALID":                 "CRL is not yet valid",
	"CRL_HAS_EXPIRED":                   "CRL has expired",
	"DEPTH_ZERO_SELF_SIGNED_CERT":       "self-signed certificate",
	"SELF_SIGNED_CERT_IN_CHAIN":         "self-signed certificate in certificate chain",
	"UNABLE_TO_GET_ISSUER_CERT_LOCALLY": "unable to get local issuer certificate",
	"UNABLE_TO_VERIFY_LEAF_SIGNATURE":   "unable to verify the first certificate",
	"CERT_CHAIN_TOO_LONG":               "certificate chain too long",
	"CERT_REVOKED":                      "certificate revoked",
	"INVALID_CA":                        "invalid CA certificate",
	"PATH_LENGTH_EXCEEDED":              "path length constraint exceeded",
	"INVALID_PURPOSE":                   "unsuitable certificate purpose",
	"CERT_UNTRUSTED":                    "certificate not trusted",
	"PERMITTED_VIOLATION":               "permitted subtree violation",
	"UNHANDLED_CRITICAL_EXTENSION":      "unhandled critical extension",
	"UNHANDLED_CRITICAL_CRL_EXTENSION":  "unhandled critical CRL extension",
	"KEYUSAGE_NO_CRL_SIGN":              "key usage does not include CRL signing",
	"EE_KEY_TOO_SMALL":                  "EE certificate key too weak",
	"CA_KEY_TOO_SMALL":                  "CA certificate key too weak",
	"CA_MD_TOO_WEAK":                    "CA signature digest algorithm too weak",
}

// maxChain is OpenSSL's default limit on the depth of a chain.
const maxChain = 100

// verifyChain says what OpenSSL would of a peer's certificates: "" if they
// lead to an authority in the store, else the name of the last error, as
// Node's verifyError has it. Every check is made even after one failed, and
// in OpenSSL's order, since the last error is the one reported.
//
// A chain that passes is put to crypto/x509 as well, with the authority found
// as the only root, so what is accepted here is never less than what Go would
// ask for.
func verifyChain(peer []*x509.Certificate, store *certStore, server bool, secLevel int) (code, msg string) {
	if len(peer) == 0 {
		if server {
			return "", ""
		}
		return "UNABLE_TO_GET_ISSUER_CERT", verifyErrors["UNABLE_TO_GET_ISSUER_CERT"]
	}
	v := &chainVerifier{store: store, level: secLevel, now: time.Now(), usage: x509.ExtKeyUsageServerAuth}
	if server { // it verifies clients
		v.usage = x509.ExtKeyUsageClientAuth
	}
	v.verify(peer)
	code, msg = v.code, verifyErrors[v.code]
	switch code { // these have no name in Node
	case "PERMITTED_VIOLATION", "UNHANDLED_CRITICAL_EXTENSION", "UNHANDLED_CRITICAL_CRL_EXTENSION",
		"KEYUSAGE_NO_CRL_SIGN", "EE_KEY_TOO_SMALL", "CA_KEY_TOO_SMALL", "CA_MD_TOO_WEAK":
		code = "UNSPECIFIED"
	}
	return code, msg
}

type chainVerifier struct {
	store *certStore
	level int
	now   time.Time
	usage x509.ExtKeyUsage

	chain    []*x509.Certificate // from the leaf up
	anchored bool                // its end is trusted
	code     string
}

func (v *chainVerifier) fail(code string) { v.code = code }

func (v *chainVerifier) verify(peer []*x509.Certificate) {
	if keySecurity(peer[0]) < levelBits(v.level) {
		v.fail("EE_KEY_TOO_SMALL")
	}
	v.build(peer)
	v.checkExtensions()
	v.checkStrength()
	if v.store.checkCRLs {
		for i := range v.chain {
			v.checkRevoked(i)
		}
	}
	v.checkSignatures()
	if v.code != "" {
		return
	}
	if !v.anchored {
		v.fail("CERT_UNTRUSTED")
		return
	}
	end := len(v.chain) - 1
	roots, between := x509.NewCertPool(), x509.NewCertPool()
	roots.AddCert(v.chain[end])
	for _, c := range v.chain[min(1, end):end] {
		between.AddCert(c)
	}
	_, err := v.chain[0].Verify(x509.VerifyOptions{Roots: roots, Intermediates: between, CurrentTime: v.now, KeyUsages: []x509.ExtKeyUsage{v.usage}})
	if err != nil {
		v.fail(goVerifyError(err))
	}
}

func goVerifyError(err error) string {
	var invalid x509.CertificateInvalidError
	if errors.As(err, &invalid) {
		switch invalid.Reason {
		case x509.Expired:
			return "CERT_HAS_EXPIRED"
		case x509.IncompatibleUsage:
			return "INVALID_PURPOSE"
		case x509.NotAuthorizedToSign:
			return "INVALID_CA"
		case x509.TooManyIntermediates:
			return "PATH_LENGTH_EXCEEDED"
		case x509.CANotAuthorizedForThisName, x509.NameConstraintsWithoutSANs, x509.UnconstrainedName, x509.TooManyConstraints:
			return "PERMITTED_VIOLATION"
		}
	}
	var critical x509.UnhandledCriticalExtension
	if errors.As(err, &critical) {
		return "UNHANDLED_CRITICAL_EXTENSION"
	}
	return "CERT_UNTRUSTED"
}

// build finds the issuers, in the store first and then among what the peer
// sent, up to one that signed itself.
func (v *chainVerifier) build(peer []*x509.Certificate) {
	v.chain = []*x509.Certificate{peer[0]}
	inStore := false // the last one came from the store
	for {
		last := v.chain[len(v.chain)-1]
		if v.store.partialChain && (inStore || v.store.contains(last)) {
			v.anchored = true
			return
		}
		if signedItself(last) {
			if inStore || v.store.contains(last) {
				v.anchored = true
			} else if len(v.chain) == 1 {
				v.fail("DEPTH_ZERO_SELF_SIGNED_CERT")
			} else {
				v.fail("SELF_SIGNED_CERT_IN_CHAIN")
			}
			return
		}
		if len(v.chain) > maxChain {
			v.fail("CERT_CHAIN_TOO_LONG")
			return
		}
		if issuer := v.issuerOf(last, v.store.named(last.RawIssuer)); issuer != nil {
			v.chain = append(v.chain, issuer)
			inStore = true
			continue
		}
		if inStore {
			v.fail("UNABLE_TO_GET_ISSUER_CERT")
			return
		}
		issuer := v.issuerOf(last, peer[1:])
		if issuer == nil || slices.ContainsFunc(v.chain, issuer.Equal) {
			v.fail("UNABLE_TO_GET_ISSUER_CERT_LOCALLY")
			return
		}
		v.chain = append(v.chain, issuer)
	}
}

// issuerOf picks the issuer of c: one whose names and key identifier fit,
// and rather one that is valid now, or else the one that was valid last.
func (v *chainVerifier) issuerOf(c *x509.Certificate, from []*x509.Certificate) *x509.Certificate {
	var best *x509.Certificate
	for _, o := range from {
		if !issued(o, c) {
			continue
		}
		if !v.now.Before(o.NotBefore) && !v.now.After(o.NotAfter) {
			return o
		}
		if best == nil || o.NotAfter.After(best.NotAfter) {
			best = o
		}
	}
	return best
}

func issued(issuer, c *x509.Certificate) bool {
	if !bytes.Equal(issuer.RawSubject, c.RawIssuer) {
		return false
	}
	if len(c.AuthorityKeyId) > 0 && len(issuer.SubjectKeyId) > 0 && !bytes.Equal(c.AuthorityKeyId, issuer.SubjectKeyId) {
		return false
	}
	return issuer.KeyUsage == 0 || issuer.KeyUsage&x509.KeyUsageCertSign != 0 || issuer.Equal(c)
}

func signedItself(c *x509.Certificate) bool {
	return bytes.Equal(c.RawSubject, c.RawIssuer) &&
		(len(c.AuthorityKeyId) == 0 || len(c.SubjectKeyId) == 0 || bytes.Equal(c.AuthorityKeyId, c.SubjectKeyId))
}

func (v *chainVerifier) checkExtensions() {
	below := 0 // authorities under this one that did not issue themselves
	for i, c := range v.chain {
		if len(c.UnhandledCriticalExtensions) > 0 {
			v.fail("UNHANDLED_CRITICAL_EXTENSION")
		}
		// A version 1 root has no extensions to say that it is one.
		if i > 0 && !c.IsCA && (c.BasicConstraintsValid || c.Version >= 3 && c.KeyUsage&x509.KeyUsageCertSign == 0) {
			v.fail("INVALID_CA")
		}
		if !v.fitsPurpose(c, i == 0) {
			v.fail("INVALID_PURPOSE")
		}
		if i > 1 || i == 1 && c.IsCA {
			if c.BasicConstraintsValid && (c.MaxPathLen > 0 || c.MaxPathLenZero) && below > c.MaxPathLen {
				v.fail("PATH_LENGTH_EXCEEDED")
			}
		}
		if i > 0 && !bytes.Equal(c.RawSubject, c.RawIssuer) {
			below++
		}
	}
}

// fitsPurpose holds the key usages against what TLS needs of them. Unlike
// Go, OpenSSL does not take "any" for an answer.
func (v *chainVerifier) fitsPurpose(c *x509.Certificate, leaf bool) bool {
	if len(c.ExtKeyUsage)+len(c.UnknownExtKeyUsage) > 0 && !slices.Contains(c.ExtKeyUsage, v.usage) {
		gated := v.usage == x509.ExtKeyUsageServerAuth && (slices.Contains(c.ExtKeyUsage, x509.ExtKeyUsageNetscapeServerGatedCrypto) ||
			slices.Contains(c.ExtKeyUsage, x509.ExtKeyUsageMicrosoftServerGatedCrypto))
		if !gated {
			return false
		}
	}
	if !leaf || c.KeyUsage == 0 {
		return true
	}
	need := x509.KeyUsageDigitalSignature | x509.KeyUsageKeyAgreement
	if v.usage == x509.ExtKeyUsageServerAuth {
		need |= x509.KeyUsageKeyEncipherment
	}
	return c.KeyUsage&need != 0
}

// levelBits is the strength an OpenSSL security level asks for.
func levelBits(level int) int { return []int{0, 80, 112, 128, 192, 256}[level] }

func (v *chainVerifier) checkStrength() {
	need := levelBits(v.level)
	for i, c := range v.chain {
		if i > 0 && keySecurity(c) < need {
			v.fail("CA_KEY_TOO_SMALL")
		}
		// nobody relies on the signature of the last one
		if i < len(v.chain)-1 && signatureSecurity(c.SignatureAlgorithm) < need {
			v.fail("CA_MD_TOO_WEAK")
		}
	}
}

func keySecurity(c *x509.Certificate) int {
	switch k := c.PublicKey.(type) {
	case *rsa.PublicKey:
		for level := 5; level > 0; level-- {
			if k.N.BitLen() >= minRSABits(level) {
				return levelBits(level)
			}
		}
		return 0
	case *ecdsa.PublicKey:
		return k.Curve.Params().BitSize / 2
	case ed25519.PublicKey:
		return 128
	}
	return 0
}

func signatureSecurity(a x509.SignatureAlgorithm) int {
	switch a {
	case x509.SHA256WithRSA, x509.SHA256WithRSAPSS, x509.ECDSAWithSHA256, x509.DSAWithSHA256, x509.PureEd25519:
		return 128
	case x509.SHA384WithRSA, x509.SHA384WithRSAPSS, x509.ECDSAWithSHA384:
		return 192
	case x509.SHA512WithRSA, x509.SHA512WithRSAPSS, x509.ECDSAWithSHA512:
		return 256
	case x509.SHA1WithRSA, x509.ECDSAWithSHA1, x509.DSAWithSHA1:
		return 63
	}
	return 0
}

// revocationList is a CRL. x509.RevocationList does not take those of version
// 1, which OpenSSL does.
type revocationList struct {
	*pkix.CertificateList
	issuer []byte
}

func parseCRL(der []byte) (*revocationList, error) {
	list, err := x509.ParseDERCRL(der) //nolint:staticcheck // see revocationList
	if err != nil {
		return nil, err
	}
	// The issuer as it was encoded follows the version, if there is one, and
	// the algorithm.
	var field asn1.RawValue
	if _, err := asn1.Unmarshal(list.TBSCertList.Raw, &field); err != nil {
		return nil, err
	}
	rest := field.Bytes
	skip := 2
	if len(rest) > 0 && rest[0] == asn1.TagInteger {
		skip = 3
	}
	for range skip {
		if rest, err = asn1.Unmarshal(rest, &field); err != nil {
			return nil, err
		}
	}
	return &revocationList{list, field.FullBytes}, nil
}

// checkRevoked looks the i-th certificate up in the list of its issuer.
func (v *chainVerifier) checkRevoked(i int) {
	c := v.chain[i]
	issuer := v.chain[min(i+1, len(v.chain)-1)]
	var list *revocationList
	for _, l := range v.store.crls {
		if !bytes.Equal(l.issuer, c.RawIssuer) {
			continue
		}
		// the newest one that is in force
		if list == nil || v.crlInForce(l) && (!v.crlInForce(list) || l.TBSCertList.ThisUpdate.After(list.TBSCertList.ThisUpdate)) {
			list = l
		}
	}
	if list == nil {
		v.fail("UNABLE_TO_GET_CRL")
		return
	}
	if !bytes.Equal(issuer.RawSubject, list.issuer) {
		v.fail("UNABLE_TO_GET_ISSUER_CERT")
		return
	}
	if issuer.KeyUsage != 0 && issuer.KeyUsage&x509.KeyUsageCRLSign == 0 {
		v.fail("KEYUSAGE_NO_CRL_SIGN")
	}
	if v.now.Before(list.TBSCertList.ThisUpdate) {
		v.fail("CRL_NOT_YET_VALID")
	} else if !v.crlInForce(list) {
		v.fail("CRL_HAS_EXPIRED")
	}
	//nolint:staticcheck // see revocationList
	if issuer.CheckCRLSignature(list.CertificateList) != nil {
		v.fail("CRL_SIGNATURE_FAILURE")
	}
	for _, e := range list.TBSCertList.Extensions {
		if e.Critical {
			v.fail("UNHANDLED_CRITICAL_CRL_EXTENSION")
		}
	}
	for _, r := range list.TBSCertList.RevokedCertificates {
		if r.SerialNumber.Cmp(c.SerialNumber) == 0 {
			v.fail("CERT_REVOKED")
		}
	}
}

func (v *chainVerifier) crlInForce(l *revocationList) bool {
	return !v.now.Before(l.TBSCertList.ThisUpdate) && (l.TBSCertList.NextUpdate.IsZero() || !v.now.After(l.TBSCertList.NextUpdate))
}

func (v *chainVerifier) checkSignatures() {
	end := len(v.chain) - 1
	if end == 0 && !v.anchored && !v.store.partialChain && !signedItself(v.chain[0]) {
		v.fail("UNABLE_TO_VERIFY_LEAF_SIGNATURE")
	}
	for i := end; i >= 0; i-- {
		c := v.chain[i]
		if i < end && v.chain[i+1].CheckSignature(c.SignatureAlgorithm, c.RawTBSCertificate, c.Signature) != nil {
			v.fail("CERT_SIGNATURE_FAILURE")
		}
		if v.now.Before(c.NotBefore) {
			v.fail("CERT_NOT_YET_VALID")
		}
		if v.now.After(c.NotAfter) {
			v.fail("CERT_HAS_EXPIRED")
		}
	}
}
