package crypto

import (
	"crypto"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apiserver/pkg/authentication/user"
)

// KeyPairGenerator generates a cryptographic key pair.
type KeyPairGenerator interface {
	GenerateKeyPair() (crypto.PublicKey, crypto.PrivateKey, error)
	// Matches returns nil if pub is consistent with a key pair
	// that a generator with the same parameters would
	// produce. Returns a non-nil error describing the mismatch
	// otherwise.
	Matches(pub crypto.PublicKey) error
}

// NewSigningCertificate creates a CA certificate.
// By default it creates a self-signed root CA. Use WithSigner to create an
// intermediate CA signed by a parent CA.
// The name parameter is used as the CommonName unless overridden with WithSubject.
// Optional: WithSigner, WithSubject, WithLifetime (defaults to DefaultCACertificateLifetimeDuration).
func NewSigningCertificate(name string, keyGen KeyPairGenerator, opts ...CertificateOption) (*TLSCertificateConfig, error) {
	o := &CertificateOptions{
		lifetime: DefaultCACertificateLifetimeDuration,
		now:      time.Now,
	}
	for _, opt := range opts {
		opt(o)
	}

	subject := pkix.Name{CommonName: name}
	if o.subject != nil {
		subject = *o.subject
	}

	publicKey, privateKey, err := keyGen.GenerateKeyPair()
	if err != nil {
		return nil, fmt.Errorf("failed to generate key pair: %w", err)
	}
	subjectKeyId, err := SubjectKeyIDFromPublicKey(publicKey)
	if err != nil {
		return nil, fmt.Errorf("failed to compute subject key ID: %w", err)
	}

	if o.signer != nil {
		// Intermediate CA signed by the provided signer.
		authorityKeyId := o.signer.Config.Certs[0].SubjectKeyId
		template := newSigningCertificateTemplateForDuration(subject, o.lifetime, o.now, authorityKeyId, subjectKeyId)
		template.SignatureAlgorithm = 0
		template.KeyUsage = KeyUsageForPublicKey(publicKey) | x509.KeyUsageCertSign

		cert, err := o.signer.SignCertificate(template, publicKey)
		if err != nil {
			return nil, fmt.Errorf("failed to sign certificate: %w", err)
		}

		return &TLSCertificateConfig{
			Certs: append([]*x509.Certificate{cert}, o.signer.Config.Certs...),
			Key:   privateKey,
		}, nil
	}

	// Self-signed root CA. AuthorityKeyId and SubjectKeyId match.
	template := newSigningCertificateTemplateForDuration(subject, o.lifetime, o.now, subjectKeyId, subjectKeyId)
	template.SignatureAlgorithm = 0
	template.KeyUsage = KeyUsageForPublicKey(publicKey) | x509.KeyUsageCertSign

	cert, err := signCertificate(template, publicKey, template, privateKey)
	if err != nil {
		return nil, fmt.Errorf("failed to sign certificate: %w", err)
	}

	return &TLSCertificateConfig{
		Certs: []*x509.Certificate{cert},
		Key:   privateKey,
	}, nil
}

// CrossSignCA issues a CA certificate for target's existing key, signed by
// previous. The result is a forward "bridge": clients that trust previous can
// validate chains that end in target's key.
//
// The template is built directly from target.Certs[0]: its public key,
// RawSubject and SubjectKeyId are copied verbatim, never re-encoded or
// recomputed, because a mismatched subject or SKI breaks OpenSSL path
// building (legacy roots carry SHA-1 SKIs). The signature algorithm is left
// to be auto-detected from previous's key.
//
// Optional: WithLifetime (defaults to DefaultCACertificateLifetimeDuration),
// WithNow, WithExtensions. NotAfter is clamped to previous's NotAfter after
// options are applied. WithSigner and WithSubject are rejected. It is an
// error when previous has expired at now, or when the clamped NotAfter is
// not after NotBefore.
func CrossSignCA(target *TLSCertificateConfig, previous *CA, opts ...CertificateOption) (*x509.Certificate, error) {
	if target == nil || len(target.Certs) == 0 {
		return nil, fmt.Errorf("cross-signing target has no certificate")
	}
	if previous == nil || previous.Config == nil || len(previous.Config.Certs) == 0 {
		return nil, fmt.Errorf("cross-signing CA has no certificate")
	}

	o := &CertificateOptions{
		lifetime: DefaultCACertificateLifetimeDuration,
		now:      time.Now,
	}
	for _, opt := range opts {
		opt(o)
	}
	if o.signer != nil {
		return nil, fmt.Errorf("WithSigner is not supported by CrossSignCA; the previous CA is the signer")
	}
	if o.subject != nil {
		return nil, fmt.Errorf("WithSubject is not supported by CrossSignCA; the subject is copied from the target")
	}

	targetCert := target.Certs[0]
	previousCert := previous.Config.Certs[0]
	if now := o.now(); !now.Before(previousCert.NotAfter) {
		return nil, fmt.Errorf("cross-signing CA %q expired at %s", previousCert.Subject.CommonName, previousCert.NotAfter.UTC().Format(time.RFC3339))
	}

	template := &x509.Certificate{
		RawSubject:            targetCert.RawSubject,
		SubjectKeyId:          targetCert.SubjectKeyId,
		AuthorityKeyId:        previousCert.SubjectKeyId,
		NotBefore:             o.now().Add(-1 * time.Second),
		NotAfter:              o.now().Add(o.lifetime),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              KeyUsageForPublicKey(targetCert.PublicKey) | x509.KeyUsageCertSign,
	}
	for _, fn := range o.extensionFns {
		if err := fn(template); err != nil {
			return nil, fmt.Errorf("failed to apply certificate extension: %w", err)
		}
	}
	if template.NotAfter.After(previousCert.NotAfter) {
		template.NotAfter = previousCert.NotAfter
	}
	if !template.NotAfter.After(template.NotBefore) {
		return nil, fmt.Errorf("cross-signed certificate would not be valid: NotAfter %s is not after NotBefore %s",
			template.NotAfter.UTC().Format(time.RFC3339), template.NotBefore.UTC().Format(time.RFC3339))
	}

	cert, err := previous.SignCertificate(template, targetCert.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("failed to cross-sign certificate: %w", err)
	}
	return cert, nil
}

// NewServerCertificate creates a server/serving certificate signed by this CA.
// Optional: WithLifetime (defaults to DefaultCertificateLifetimeDuration), WithExtensions.
func (ca *CA) NewServerCertificate(hostnames sets.Set[string], keyGen KeyPairGenerator, opts ...CertificateOption) (*TLSCertificateConfig, error) {
	o := &CertificateOptions{
		lifetime: DefaultCertificateLifetimeDuration,
		now:      time.Now,
	}
	for _, opt := range opts {
		opt(o)
	}

	publicKey, privateKey, err := keyGen.GenerateKeyPair()
	if err != nil {
		return nil, fmt.Errorf("failed to generate key pair: %w", err)
	}
	subjectKeyId, err := SubjectKeyIDFromPublicKey(publicKey)
	if err != nil {
		return nil, fmt.Errorf("failed to compute subject key ID: %w", err)
	}

	sortedHostnames := sets.List(hostnames)
	authorityKeyId := ca.Config.Certs[0].SubjectKeyId
	template := newServerCertificateTemplateForDuration(
		pkix.Name{CommonName: sortedHostnames[0]},
		sortedHostnames,
		o.lifetime,
		o.now,
		authorityKeyId,
		subjectKeyId,
	)
	// Let x509.CreateCertificate auto-detect the signature algorithm from the CA's key.
	template.SignatureAlgorithm = 0
	template.KeyUsage = KeyUsageForPublicKey(publicKey)

	for _, fn := range o.extensionFns {
		if err := fn(template); err != nil {
			return nil, fmt.Errorf("failed to apply certificate extension: %w", err)
		}
	}

	cert, err := ca.SignCertificate(template, publicKey)
	if err != nil {
		return nil, fmt.Errorf("failed to sign certificate: %w", err)
	}

	return &TLSCertificateConfig{
		Certs: append([]*x509.Certificate{cert}, ca.Config.Certs...),
		Key:   privateKey,
	}, nil
}

// NewClientCertificate creates a client certificate signed by this CA.
// Optional: WithLifetime (defaults to DefaultCertificateLifetimeDuration).
func (ca *CA) NewClientCertificate(u user.Info, keyGen KeyPairGenerator, opts ...CertificateOption) (*TLSCertificateConfig, error) {
	o := &CertificateOptions{
		lifetime: DefaultCertificateLifetimeDuration,
		now:      time.Now,
	}
	for _, opt := range opts {
		opt(o)
	}

	publicKey, privateKey, err := keyGen.GenerateKeyPair()
	if err != nil {
		return nil, fmt.Errorf("failed to generate key pair: %w", err)
	}
	subjectKeyId, err := SubjectKeyIDFromPublicKey(publicKey)
	if err != nil {
		return nil, fmt.Errorf("failed to compute subject key ID: %w", err)
	}

	authorityKeyId := ca.Config.Certs[0].SubjectKeyId
	template := NewClientCertificateTemplateForDuration(UserToSubject(u), o.lifetime, o.now)
	template.AuthorityKeyId = authorityKeyId
	template.SubjectKeyId = subjectKeyId
	// Let x509.CreateCertificate auto-detect the signature algorithm from the CA's key.
	template.SignatureAlgorithm = 0
	template.KeyUsage = KeyUsageForPublicKey(publicKey)

	cert, err := ca.SignCertificate(template, publicKey)
	if err != nil {
		return nil, fmt.Errorf("failed to sign certificate: %w", err)
	}

	return &TLSCertificateConfig{
		Certs: append([]*x509.Certificate{cert}, ca.Config.Certs...),
		Key:   privateKey,
	}, nil
}

// NewPeerCertificate creates a peer certificate (both server and client auth)
// signed by this CA.
// Optional: WithLifetime (defaults to DefaultCertificateLifetimeDuration), WithExtensions.
func (ca *CA) NewPeerCertificate(hostnames sets.Set[string], u user.Info, keyGen KeyPairGenerator, opts ...CertificateOption) (*TLSCertificateConfig, error) {
	o := &CertificateOptions{
		lifetime: DefaultCertificateLifetimeDuration,
		now:      time.Now,
	}
	for _, opt := range opts {
		opt(o)
	}

	publicKey, privateKey, err := keyGen.GenerateKeyPair()
	if err != nil {
		return nil, fmt.Errorf("failed to generate key pair: %w", err)
	}
	subjectKeyId, err := SubjectKeyIDFromPublicKey(publicKey)
	if err != nil {
		return nil, fmt.Errorf("failed to compute subject key ID: %w", err)
	}

	sortedHostnames := sets.List(hostnames)
	authorityKeyId := ca.Config.Certs[0].SubjectKeyId

	// Start from a server certificate template for the hostnames.
	template := newServerCertificateTemplateForDuration(
		pkix.Name{CommonName: sortedHostnames[0]},
		sortedHostnames,
		o.lifetime,
		o.now,
		authorityKeyId,
		subjectKeyId,
	)
	// Let x509.CreateCertificate auto-detect the signature algorithm from the CA's key.
	template.SignatureAlgorithm = 0
	template.KeyUsage = KeyUsageForPublicKey(publicKey)

	// Set subject from user info for client authentication.
	template.Subject = UserToSubject(u)

	// Enable both server and client authentication.
	template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}

	for _, fn := range o.extensionFns {
		if err := fn(template); err != nil {
			return nil, fmt.Errorf("failed to apply certificate extension: %w", err)
		}
	}

	cert, err := ca.SignCertificate(template, publicKey)
	if err != nil {
		return nil, fmt.Errorf("failed to sign certificate: %w", err)
	}

	return &TLSCertificateConfig{
		Certs: append([]*x509.Certificate{cert}, ca.Config.Certs...),
		Key:   privateKey,
	}, nil
}
