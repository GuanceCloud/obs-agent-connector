package install

import (
	"crypto"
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
	"os"
	"time"
)

func copilotLoopbackHost(host string) bool {
	return host == "localhost" || (net.ParseIP(host) != nil && net.ParseIP(host).IsLoopback())
}

func validateCopilotCertificateFiles(paths map[string]string, host string) error {
	pair, err := tls.LoadX509KeyPair(paths["certFile"], paths["keyFile"])
	if err != nil {
		return err
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return err
	}
	ca, err := os.ReadFile(paths["caFile"])
	if err != nil {
		return err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return errors.New("invalid Copilot receiver CA")
	}
	_, err = leaf.Verify(x509.VerifyOptions{DNSName: host, Roots: pool, CurrentTime: time.Now().Add(24 * time.Hour)})
	return err
}

func newCopilotCertificates(paths map[string]string, caKeyPath string) (map[string][]byte, error) {
	serial := func() (*big.Int, error) { return rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128)) }
	var ca *x509.Certificate
	var signer crypto.Signer
	writes := map[string][]byte{}
	// A healthy managed CA remains stable when its leaf certificate is renewed.
	if caPEM, err := os.ReadFile(paths["caFile"]); err == nil {
		if block, _ := pem.Decode(caPEM); block != nil {
			candidate, parseErr := x509.ParseCertificate(block.Bytes)
			keyPEM, keyErr := os.ReadFile(caKeyPath)
			keyBlock, _ := pem.Decode(keyPEM)
			if parseErr == nil && keyErr == nil && keyBlock != nil && candidate.IsCA && candidate.NotAfter.After(time.Now().AddDate(1, 0, 1)) {
				if key, err := x509.ParsePKCS8PrivateKey(keyBlock.Bytes); err == nil {
					if keySigner, ok := key.(crypto.Signer); ok {
						public, _ := x509.MarshalPKIXPublicKey(keySigner.Public())
						if string(public) == string(candidate.RawSubjectPublicKeyInfo) {
							ca, signer = candidate, keySigner
						}
					}
				}
			}
		}
	}
	if ca == nil {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		number, err := serial()
		if err != nil {
			return nil, err
		}
		template := &x509.Certificate{SerialNumber: number, Subject: pkix.Name{CommonName: "obs-agent-connector local Copilot CA"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(10, 0, 0), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign}
		der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
		if err != nil {
			return nil, err
		}
		ca, err = x509.ParseCertificate(der)
		if err != nil {
			return nil, err
		}
		signer = key
		private, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			return nil, err
		}
		writes[paths["caFile"]] = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		writes[caKeyPath] = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private})
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	number, err := serial()
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{SerialNumber: number, Subject: pkix.Name{CommonName: "localhost"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(1, 0, 0), DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, key.Public(), signer)
	if err != nil {
		return nil, err
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	writes[paths["certFile"]] = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	writes[paths["keyFile"]] = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private})
	return writes, nil
}
