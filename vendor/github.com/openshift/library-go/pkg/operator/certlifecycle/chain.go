package certlifecycle

import (
	"bytes"
	"crypto/x509"
	"errors"
	"fmt"
	"time"

	"k8s.io/client-go/util/cert"
)

// ParseChain parses every CERTIFICATE block of pem, in order. It fails when
// there are none or when any block does not parse.
func ParseChain(pem []byte) ([]*x509.Certificate, error) {
	certs, err := cert.ParseCertsPEM(pem)
	if err != nil {
		return nil, fmt.Errorf("parsing certificate chain: %w", err)
	}
	return certs, nil
}

// InBundle reports whether bundle holds a certificate byte-identical to c.
func InBundle(c *x509.Certificate, bundle []*x509.Certificate) bool {
	for _, b := range bundle {
		if bytes.Equal(b.Raw, c.Raw) {
			return true
		}
	}
	return false
}

// isSelfSigned reports whether c names itself as issuer and verifies its own
// signature.
func isSelfSigned(c *x509.Certificate) bool {
	return bytes.Equal(c.RawIssuer, c.RawSubject) && c.CheckSignatureFrom(c) == nil
}

// findIssuer returns the first certificate in pool, other than c, that issued c.
func findIssuer(c *x509.Certificate, pool []*x509.Certificate) *x509.Certificate {
	for _, p := range pool {
		if p != c && bytes.Equal(p.RawSubject, c.RawIssuer) && c.CheckSignatureFrom(p) == nil {
			return p
		}
	}
	return nil
}

// directChain follows issuer links up from the first certificate, ignoring
// bridges.
func directChain(chain []*x509.Certificate) []*x509.Certificate {
	if len(chain) == 0 {
		return nil
	}
	out := []*x509.Certificate{chain[0]}
	cur := chain[0]
	for range chain { // bounded walk
		if isSelfSigned(cur) {
			break
		}
		next := findIssuer(cur, chain)
		if next == nil {
			break
		}
		out = append(out, next)
		cur = next
	}
	return out
}

// bridgesFor returns the certificates in chain that have c's subject and key
// but were signed by someone else.
func bridgesFor(c *x509.Certificate, chain []*x509.Certificate) []*x509.Certificate {
	var out []*x509.Certificate
	for _, b := range chain {
		if b != c && !isSelfSigned(b) &&
			bytes.Equal(b.RawSubject, c.RawSubject) &&
			bytes.Equal(b.SubjectKeyId, c.SubjectKeyId) &&
			!bytes.Equal(b.RawIssuer, c.RawIssuer) {
			out = append(out, b)
		}
	}
	return out
}

// anchorOf returns the first certificate of the direct chain that bundle
// holds, or the top of the direct chain if none is trusted yet.
func anchorOf(chain, bundle []*x509.Certificate) *x509.Certificate {
	direct := directChain(chain)
	for _, c := range direct {
		if InBundle(c, bundle) {
			return c
		}
	}
	if len(direct) == 0 {
		return nil
	}
	return direct[len(direct)-1]
}

// verifyAgainst verifies c at now against the roots in bundle, using
// intermediates to build the path. Any extended key usage is accepted.
func verifyAgainst(c *x509.Certificate, intermediates, bundle []*x509.Certificate, now time.Time) error {
	roots, pool := x509.NewCertPool(), x509.NewCertPool()
	for _, b := range bundle {
		roots.AddCert(b)
	}
	for _, i := range intermediates {
		pool.AddCert(i)
	}
	_, err := c.Verify(x509.VerifyOptions{
		Roots:         roots,
		Intermediates: pool,
		CurrentTime:   now,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	})
	return err
}

// notYetValidUntil returns the NotBefore of the certificate a verifyAgainst
// error reports as not yet valid at now, or the zero time when the error is
// anything else.
func notYetValidUntil(err error, now time.Time) time.Time {
	var invalid x509.CertificateInvalidError
	if errors.As(err, &invalid) && invalid.Reason == x509.Expired && invalid.Cert != nil && now.Before(invalid.Cert.NotBefore) {
		return invalid.Cert.NotBefore
	}
	return time.Time{}
}

// describeVerifyError describes a verifyAgainst error without the time it ran
// at, so that the description stays the same while the cause does.
func describeVerifyError(err error, now time.Time) string {
	var invalid x509.CertificateInvalidError
	if errors.As(err, &invalid) && invalid.Reason == x509.Expired && invalid.Cert != nil {
		if now.Before(invalid.Cert.NotBefore) {
			return fmt.Sprintf("certificate %q is not yet valid", invalid.Cert.Subject.CommonName)
		}
		return fmt.Sprintf("certificate %q has expired", invalid.Cert.Subject.CommonName)
	}
	return err.Error()
}
