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
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"time"
)

// CAEnv is the environment variable that holds the certificate of the
// [CA], as [CA.Env] returns it, which the container trusts. It's only
// set when network_path_allowlist has hosts.
const CAEnv = "ASBX_NET_CA"

// caValidity is how long the [CA] and its certificates last (7d), as
// long as a session's bridge certificates.
const caValidity = (24 * time.Hour) * 7

// CA is the certificate authority the host serves the hosts that
// network_path_allowlist limits with, so that it can read their
// requests. It exists only in memory on the host, only its certificate
// is given to the container, and it can only sign the domains it was
// made for.
type CA struct {
	cert *x509.Certificate
	key  crypto.Signer

	// leaves are the certificates signed so far, by hostname.
	leaves sync.Map
}

// newKey returns a new key for a certificate. ECDSA P-256, rather than
// ed25519, since not every TLS client accepts ed25519.
func newKey() (*ecdsa.PrivateKey, error) {
	return ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
}

// newSerial returns a random certificate serial number.
func newSerial() (*big.Int, error) {
	return rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
}

// NewCA returns a new [CA] that can only sign certificates for domains,
// X.509 name constraints as [Allowlist.InterceptDomains] returns them.
func NewCA(domains []string) (*CA, error) {
	if len(domains) == 0 {
		return nil, errors.New("a network_path_allowlist CA needs at least one domain")
	}

	key, err := newKey()
	if err != nil {
		return nil, err
	}

	serial, err := newSerial()
	if err != nil {
		return nil, err
	}

	now := time.Now()
	template := &x509.Certificate{
		SerialNumber:                serial,
		Subject:                     pkix.Name{CommonName: "asbx network_path_allowlist"},
		NotBefore:                   now.Add(-time.Minute),
		NotAfter:                    now.Add(caValidity),
		IsCA:                        true,
		BasicConstraintsValid:       true,
		MaxPathLenZero:              true,
		KeyUsage:                    x509.KeyUsageCertSign,
		PermittedDNSDomainsCritical: true,
		PermittedDNSDomains:         domains,
	}

	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		return nil, fmt.Errorf("create network_path_allowlist ca: %w", err)
	}

	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}

	return &CA{cert: cert, key: key}, nil
}

// Certificate returns the certificate for host, signing it the first
// time it's asked for.
func (c *CA) Certificate(host string) (*tls.Certificate, error) {
	if leaf, ok := c.leaves.Load(host); ok {
		return leaf.(*tls.Certificate), nil //nolint:errcheck,forcetypeassert // Why: only ever stored as one.
	}

	key, err := newKey()
	if err != nil {
		return nil, err
	}

	serial, err := newSerial()
	if err != nil {
		return nil, err
	}

	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: host},
		DNSNames:     []string{host},
		NotBefore:    now.Add(-time.Minute),
		NotAfter:     c.cert.NotAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}

	der, err := x509.CreateCertificate(rand.Reader, template, c.cert, key.Public(), c.key)
	if err != nil {
		return nil, fmt.Errorf("sign a certificate for %s: %w", host, err)
	}

	leaf, _ := c.leaves.LoadOrStore(host, &tls.Certificate{
		Certificate: [][]byte{der, c.cert.Raw},
		PrivateKey:  key,
	})

	return leaf.(*tls.Certificate), nil //nolint:errcheck,forcetypeassert // Why: see above.
}

// PEM returns the CA's certificate as PEM.
func (c *CA) PEM() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.cert.Raw})
}

// Env returns the value of [CAEnv]: the CA's certificate, as base64
// encoded PEM, so it's one line.
func (c *CA) Env() string {
	return base64.StdEncoding.EncodeToString(c.PEM())
}
