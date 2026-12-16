// Copyright (C) 2026 asbx contributors
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with this program. If not, see <https://www.gnu.org/licenses/>.
//
// SPDX-License-Identifier: GPL-3.0

package netbridge

import (
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"testing"

	"gotest.tools/v3/assert"
)

// verify verifies the certificate ca signs for host against ca's
// certificate alone.
func verify(t *testing.T, ca *CA, host string) error {
	t.Helper()

	cert, err := ca.Certificate(host)
	assert.NilError(t, err)

	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	assert.NilError(t, err)

	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)

	_, err = leaf.Verify(x509.VerifyOptions{DNSName: host, Roots: roots})

	return err
}

// TestCA verifies that the CA signs certificates that verify for the
// domains it's limited to, and that ones for anything else don't, even
// though it signed them.
func TestCA(t *testing.T) {
	ca, err := NewCA([]string{"github.com", ".forge.test"})
	assert.NilError(t, err)

	assert.NilError(t, verify(t, ca, "github.com"))
	assert.NilError(t, verify(t, ca, "api.github.com"))
	assert.NilError(t, verify(t, ca, "git.forge.test"))

	// Name constraints keep it from vouching for anything else.
	assert.ErrorContains(t, verify(t, ca, "example.com"), "constraint")
	assert.ErrorContains(t, verify(t, ca, "forge.test"), "constraint")
	assert.ErrorContains(t, verify(t, ca, "evilgithub.com"), "constraint")
}

// TestCACachesCertificates verifies that a host's certificate is signed
// once and reused.
func TestCACachesCertificates(t *testing.T) {
	ca, err := NewCA([]string{"github.com"})
	assert.NilError(t, err)

	a, err := ca.Certificate("github.com")
	assert.NilError(t, err)

	b, err := ca.Certificate("github.com")
	assert.NilError(t, err)

	assert.Equal(t, a, b)
}

// TestCAEnv verifies that the CA's environment variable is its
// certificate, and nothing else, such as its key.
func TestCAEnv(t *testing.T) {
	ca, err := NewCA([]string{"github.com"})
	assert.NilError(t, err)

	data, err := base64.StdEncoding.DecodeString(ca.Env())
	assert.NilError(t, err)

	block, rest := pem.Decode(data)
	assert.Assert(t, block != nil)
	assert.Equal(t, block.Type, "CERTIFICATE")
	assert.Equal(t, len(rest), 0)
	assert.DeepEqual(t, block.Bytes, ca.cert.Raw)
}

// TestNewCANoDomains verifies that a CA can't be made without domains,
// which would leave it unconstrained.
func TestNewCANoDomains(t *testing.T) {
	_, err := NewCA(nil)
	assert.ErrorContains(t, err, "at least one domain")
}
