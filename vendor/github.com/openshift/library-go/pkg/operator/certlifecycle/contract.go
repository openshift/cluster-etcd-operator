package certlifecycle

import (
	"crypto/x509"
	"sort"
	"strings"
	"time"

	"github.com/openshift/api/annotations"

	"github.com/openshift/library-go/pkg/pki"
)

// The on-cluster contract: annotation and label keys read by other tools
// (oc adm ocp-certificates, origin tests, must-gather). The values are
// identical to those written by pkg/operator/certrotation.
const (
	AnnotationNotBefore                        = "auth.openshift.io/certificate-not-before"
	AnnotationNotAfter                         = "auth.openshift.io/certificate-not-after"
	AnnotationIssuer                           = "auth.openshift.io/certificate-issuer"
	AnnotationHostnames                        = "auth.openshift.io/certificate-hostnames"
	AnnotationRefreshPeriod                    = "certificates.openshift.io/refresh-period"
	AnnotationTestName                         = "certificates.openshift.io/test-name"
	AnnotationAutoRegenerateAfterOfflineExpiry = "certificates.openshift.io/auto-regenerate-after-offline-expiry"

	LabelManagedCertificateType = "auth.openshift.io/managed-certificate-type"

	labelValueSigner   = "signer"
	labelValueTarget   = "target"
	labelValueCABundle = "ca-bundle"

	// BundleDataKey is the trust bundle ConfigMap key holding the PEM
	// certificates.
	BundleDataKey = "ca-bundle.crt"

	// ForceRegenerationValue is the value of the not-after annotation that
	// `oc` writes to request immediate regeneration.
	ForceRegenerationValue = "force-regeneration"
)

// ForceRegenerationRequested reports whether the not-after annotation holds
// the force-regeneration sentinel.
func ForceRegenerationRequested(annotations map[string]string) bool {
	return annotations[AnnotationNotAfter] == ForceRegenerationValue
}

// CertificateMetadata returns the labels and annotations a Certificate's
// Secret carries for the given issued leaf.
func CertificateMetadata(spec Certificate, leaf *x509.Certificate) (map[string]string, map[string]string) {
	labels := map[string]string{}
	annos := ownershipAnnotations(spec.Ownership)

	certType := spec.Template.certificateType()
	if certType == pki.CertificateTypeSigner {
		labels[LabelManagedCertificateType] = labelValueSigner
	} else {
		labels[LabelManagedCertificateType] = labelValueTarget
	}

	annos[AnnotationRefreshPeriod] = spec.Lifetime.RenewAfter.String()
	if leaf != nil {
		annos[AnnotationNotBefore] = leaf.NotBefore.Format(time.RFC3339)
		annos[AnnotationNotAfter] = leaf.NotAfter.Format(time.RFC3339)
		annos[AnnotationIssuer] = leaf.Issuer.CommonName
		if certType == pki.CertificateTypeServing || certType == pki.CertificateTypePeer {
			annos[AnnotationHostnames] = hostnamesOf(leaf)
		}
	}
	return labels, annos
}

// TrustBundleMetadata returns the labels and annotations a TrustBundle's
// ConfigMap carries.
func TrustBundleMetadata(spec TrustBundle) (map[string]string, map[string]string) {
	labels := map[string]string{LabelManagedCertificateType: labelValueCABundle}
	return labels, ownershipAnnotations(spec.Ownership)
}

func ownershipAnnotations(o Ownership) map[string]string {
	annos := map[string]string{}
	set := func(key, value string) {
		if value != "" {
			annos[key] = value
		}
	}
	set(annotations.OpenShiftComponent, o.Component)
	set(annotations.OpenShiftDescription, o.Description)
	set(AnnotationTestName, o.TestName)
	set(AnnotationAutoRegenerateAfterOfflineExpiry, o.AutoRegenerateAfterOfflineExpiry)
	return annos
}

// hostnamesOf returns the sorted, de-duplicated IP addresses and DNS names
// of the certificate joined by commas.
func hostnamesOf(leaf *x509.Certificate) string {
	seen := map[string]struct{}{}
	for _, ip := range leaf.IPAddresses {
		seen[ip.String()] = struct{}{}
	}
	for _, name := range leaf.DNSNames {
		seen[name] = struct{}{}
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return strings.Join(names, ",")
}
