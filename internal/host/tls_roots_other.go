//go:build !darwin

package host

import "crypto/x509"

func loadSystemCerts() ([]*x509.Certificate, error) { return loadOpenSSLCerts() }
