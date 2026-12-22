package host

import (
	"bytes"
	"crypto/x509"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

// loadSystemCerts returns the certificates of the user's and the machine's
// keychains that macOS trusts. Node asks the Security framework, which takes
// cgo; security(1) gives the same answers. Certificates that could not be the
// issuer of anything are left out.
func loadSystemCerts() ([]*x509.Certificate, error) {
	const tool = "/usr/bin/security"
	out, err := exec.Command(tool, "find-certificate", "-a", "-p").Output()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	var certs []*x509.Certificate
	for _, c := range uniqueCerts(parseCACerts(out)) {
		if now.Before(c.NotBefore) || now.After(c.NotAfter) || !c.IsCA && !bytes.Equal(c.RawIssuer, c.RawSubject) {
			continue
		}
		certs = append(certs, c)
	}
	dir, err := os.MkdirTemp("", "noderati-ca-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	trusted := make([]bool, len(certs))
	var wg sync.WaitGroup
	slots := make(chan struct{}, 4)
	for i, c := range certs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			file := filepath.Join(dir, strconv.Itoa(i)+".pem")
			if os.WriteFile(file, []byte(certPEM(c)), 0o600) != nil {
				return
			}
			// -L: do not go to the network; -l: any certificate will do
			trusted[i] = exec.Command(tool, "verify-cert", "-c", file, "-p", "basic", "-l", "-L", "-q").Run() == nil
		}()
	}
	wg.Wait()
	kept := certs[:0]
	for i, c := range certs {
		if trusted[i] {
			kept = append(kept, c)
		}
	}
	return kept, nil
}
