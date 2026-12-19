//go:build !go1.27

package web

import "crypto/x509"

// Go 1.26 knows no ML-DSA (see mldsa_go127.go): a key of that kind does not
// load, so no certificate Kula presents has one, and a certificate signed
// with one reads as signed with an unknown algorithm, which cannot be told
// from any other that Go does not know.

func mldsaKey(*x509.Certificate) string { return "" }

func mldsaSignature(*x509.Certificate) string { return "" }
