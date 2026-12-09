// Package certlifecycle manages certificates and trust bundles with one
// controller per object, built on pure planning functions.
//
// Callers describe what they want as plain Go values: a Certificate names the
// Secret it owns, a Template saying what kind of certificate it is, an Issuer
// (SelfSigned or IssuedBy another Certificate), a Lifetime, a KeySource that
// resolves key parameters from a PKI profile, a Policy, and Ownership
// metadata. A TrustBundle names the ConfigMap it owns and the CA
// Certificates it trusts.
//
// Templates and issuers are sealed: only the kinds defined in this package
// exist, so template/issuer compatibility is checked by Validate rather than
// left to convention.
package certlifecycle
