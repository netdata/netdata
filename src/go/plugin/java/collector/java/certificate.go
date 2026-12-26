// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// Producers outlive java.plugin. They trust only this installation's receiver
// certificate, including while its loopback port belongs to another listener.
type receiverIdentity struct {
	Certificate string `json:"certificate"`
	PrivateKey  string `json:"private_key"`
}

func newIdentity(now time.Time) (receiverIdentity, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return receiverIdentity{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return receiverIdentity{}, err
	}
	cert := &x509.Certificate{
		Subject: pkix.Name{
			CommonName: "Netdata Java receiver",
		},
		SerialNumber:          serial,
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.AddDate(10, 0, 0),
		BasicConstraintsValid: true,
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{
			x509.ExtKeyUsageServerAuth,
		},
		IPAddresses: []net.IP{net.ParseIP(protocol.ReceiverHost)},
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if err != nil {
		return receiverIdentity{}, err
	}
	secret, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return receiverIdentity{}, err
	}
	return receiverIdentity{
		Certificate: string(pem.EncodeToMemory(&pem.Block{
			Type:  "CERTIFICATE",
			Bytes: der,
		})),
		PrivateKey: string(pem.EncodeToMemory(&pem.Block{
			Type:  "PRIVATE KEY",
			Bytes: secret,
		})),
	}, nil
}

func (id receiverIdentity) keyPair() (tls.Certificate, error) {
	pair, err := tls.X509KeyPair([]byte(id.Certificate), []byte(id.PrivateKey))
	if err != nil || len(pair.Certificate) != 1 {
		return tls.Certificate{}, errors.New("invalid Java receiver identity")
	}
	cert, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil || cert.VerifyHostname(protocol.ReceiverHost) != nil || time.Now().After(cert.NotAfter) ||
		time.Now().Before(cert.NotBefore) {
		return tls.Certificate{}, errors.New("invalid or expired Java receiver certificate")
	}
	return pair, nil
}
