package host

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strings"
)

// tls_errors.go gives crypto/tls's errors the reason, code and number
// OpenSSL has for them. Everything here is in the "SSL routines" library
// (20), so an error number is 0A followed by the reason's number.

type tlsReason struct {
	num    int
	reason string
}

var (
	errNoSigAlg          = errors.New("tls: no suitable signature algorithm")
	errNoSharedCipher    = errors.New("tls: no shared cipher")
	errNoProtocols       = errors.New("tls: no protocols available")
	errUnexpectedMessage = errors.New("tls: unexpected message")
	errNoCiphers         = errors.New("tls: no ciphers available")
)

// tlsAlerts has the alerts a peer may send, by crypto/tls's text for them.
// OpenSSL numbers the reason 1000 + the alert.
var tlsAlerts = map[string]tlsReason{
	"unexpected message":              {10, "ssl/tls alert unexpected message"},
	"bad record MAC":                  {20, "ssl/tls alert bad record mac"},
	"decryption failed":               {21, "tlsv1 alert decryption failed"},
	"record overflow":                 {22, "tlsv1 alert record overflow"},
	"decompression failure":           {30, "ssl/tls alert decompression failure"},
	"handshake failure":               {40, "ssl/tls alert handshake failure"},
	"bad certificate":                 {42, "ssl/tls alert bad certificate"},
	"unsupported certificate":         {43, "ssl/tls alert unsupported certificate"},
	"revoked certificate":             {44, "ssl/tls alert certificate revoked"},
	"expired certificate":             {45, "ssl/tls alert certificate expired"},
	"unknown certificate":             {46, "ssl/tls alert certificate unknown"},
	"illegal parameter":               {47, "ssl/tls alert illegal parameter"},
	"unknown certificate authority":   {48, "tlsv1 alert unknown ca"},
	"access denied":                   {49, "tlsv1 alert access denied"},
	"error decoding message":          {50, "tlsv1 alert decode error"},
	"error decrypting message":        {51, "tlsv1 alert decrypt error"},
	"export restriction":              {60, "tlsv1 alert export restriction"},
	"protocol version not supported":  {70, "tlsv1 alert protocol version"},
	"insufficient security level":     {71, "tlsv1 alert insufficient security"},
	"internal error":                  {80, "tlsv1 alert internal error"},
	"inappropriate fallback":          {86, "tlsv1 alert inappropriate fallback"},
	"user canceled":                   {90, "tlsv1 alert user cancelled"},
	"no renegotiation":                {100, "tlsv1 alert no renegotiation"},
	"missing extension":               {109, "tlsv13 alert missing extension"},
	"unsupported extension":           {110, "tlsv1 unsupported extension"},
	"certificate unobtainable":        {111, "tlsv1 certificate unobtainable"},
	"unrecognized name":               {112, "tlsv1 unrecognized name"},
	"bad certificate status response": {113, "tlsv1 bad certificate status response"},
	"bad certificate hash value":      {114, "tlsv1 bad certificate hash value"},
	"unknown PSK identity":            {115, "tlsv1 alert unknown psk identity"},
	"certificate required":            {116, "tlsv13 alert certificate required"},
	"no application protocol":         {120, "tlsv1 alert no application protocol"},
}

// tlsLocalErrors maps a part of the text of an error found on this side.
var tlsLocalErrors = []struct {
	text string
	tlsReason
}{
	{errNoSigAlg.Error(), tlsReason{118, "no suitable signature algorithm"}},
	{errNoSharedCipher.Error(), tlsReason{193, "no shared cipher"}},
	{errNoProtocols.Error(), tlsReason{191, "no protocols available"}},
	{errNoCiphers.Error(), tlsReason{181, "no ciphers available"}},
	{"offered only unsupported versions", tlsReason{258, "unsupported protocol"}},
	{"server selected unsupported protocol version", tlsReason{258, "unsupported protocol"}},
	{"no cipher suite supported by both", tlsReason{193, "no shared cipher"}},
	{"doesn't support any of the certificate's signature algorithms", tlsReason{118, "no suitable signature algorithm"}},
	{"no ECDHE curve supported by both", tlsReason{101, "no suitable key share"}},
	{"client requested unsupported application protocols", tlsReason{235, "no application protocol"}},
	{"client didn't provide a certificate", tlsReason{199, "peer did not return a certificate"}},
	{"bad record MAC", tlsReason{281, "decryption failed or bad record mac"}},
	{"server chose an unconfigured cipher suite", tlsReason{261, "wrong cipher returned"}},
	{"invalid signature by the", tlsReason{123, "bad signature"}},
	{"oversized record", tlsReason{198, "packet length too long"}},
	{"unexpected message", tlsReason{244, "unexpected message"}},
	{"received unexpected handshake message", tlsReason{244, "unexpected message"}},
}

// tlsAlertError is an alert that we read ourselves.
type tlsAlertError byte

func (a tlsAlertError) Error() string { return fmt.Sprintf("tls: alert %d", byte(a)) }

// tlsProtocolError describes a TLS error, or returns nil if the error is the
// socket's.
func tlsProtocolError(err error, isServer bool) *netErrorInfo {
	var rh tls.RecordHeaderError
	if errors.As(err, &rh) {
		if isServer && isHTTPRequest(rh.RecordHeader[:]) {
			return sslErrorInfo(tlsReason{156, "http request"}, "")
		}
		return sslErrorInfo(tlsReason{267, "wrong version number"}, "")
	}
	var alert tlsAlertError
	if errors.As(err, &alert) {
		for _, a := range tlsAlerts {
			if a.num == int(alert) {
				return sslErrorInfo(tlsReason{1000 + a.num, a.reason}, fmt.Sprintf("SSL alert number %d", a.num))
			}
		}
	}
	text := err.Error()
	if rest, ok := strings.CutPrefix(text, "remote error: tls: "); ok {
		if a, ok := tlsAlerts[rest]; ok {
			return sslErrorInfo(tlsReason{1000 + a.num, a.reason}, fmt.Sprintf("SSL alert number %d", a.num))
		}
		return sslErrorInfo(tlsReason{1000, "ssl/tls alert " + rest}, "")
	}
	for _, l := range tlsLocalErrors {
		if strings.Contains(text, l.text) {
			return sslErrorInfo(l.tlsReason, "")
		}
	}
	// "local error: tls: ..." is a *net.OpError too, but not the socket's.
	var op *net.OpError
	if !strings.Contains(text, "tls: ") || (errors.As(err, &op) && op.Op != "local error") {
		return nil
	}
	return sslErrorInfo(tlsReason{0, "ssl handshake failure"}, text)
}

func isHTTPRequest(header []byte) bool {
	for _, m := range []string{"GET ", "POST ", "HEAD ", "PUT "} {
		if strings.HasPrefix(string(header), m) {
			return true
		}
	}
	return false
}

func sslErrorInfo(r tlsReason, extra string) *netErrorInfo {
	return &netErrorInfo{
		code:    "ERR_SSL_" + strings.ToUpper(strings.ReplaceAll(r.reason, " ", "_")),
		message: fmt.Sprintf("error:0A%06X:SSL routines::%s:%s", r.num, r.reason, extra),
		reason:  r.reason,
	}
}
