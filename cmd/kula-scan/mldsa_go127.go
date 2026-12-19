//go:build go1.27

package main

import (
	"crypto/mldsa"
	"crypto/x509"
)

// ML-DSA, the post-quantum signature of FIPS 204, came to crypto/tls and
// crypto/x509 with Go 1.27. A scanner built with it completes a handshake
// that is signed with such a key and verifies a chain signed with one; one
// built with Go 1.26 (mldsa_go126.go) does neither, and its scan of such a
// target stops at discovery (exit 2).

// mldsaKey names the parameter set of cert's key, such as "ML-DSA-65", or
// returns "" when the key is not an ML-DSA one.
func mldsaKey(cert *x509.Certificate) string {
	if key, ok := cert.PublicKey.(*mldsa.PublicKey); ok {
		return key.Parameters().String()
	}
	return ""
}

// mldsaSignature names the parameter set cert is signed with, or returns ""
// when its signature is not an ML-DSA one.
func mldsaSignature(cert *x509.Certificate) string {
	switch cert.SignatureAlgorithm {
	case x509.MLDSA44, x509.MLDSA65, x509.MLDSA87:
		return cert.SignatureAlgorithm.String()
	}
	return ""
}
