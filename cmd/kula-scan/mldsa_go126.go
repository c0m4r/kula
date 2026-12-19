//go:build !go1.27

package main

import "crypto/x509"

// Go 1.26 knows no ML-DSA (see mldsa_go127.go): a handshake signed with such
// a key does not complete, and a certificate signed with one does not verify,
// so the scan of such a target stops at discovery and nothing here is asked
// about one.

func mldsaKey(*x509.Certificate) string { return "" }

func mldsaSignature(*x509.Certificate) string { return "" }
