package install

import (
	"bytes"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"time"

	shared "github.com/GuanceCloud/obs-agent-connector/internal/core/receiver"
)

// Expired managed leaves may be repaired by an explicit install. The existing
// shared CA is a trust contract with every consumer and must remain unchanged.
func renewCopilotOwnedSharedLeaf(configPath string, cfg shared.Config, leaf *x509.Certificate, host string, explicitCA ...string) (string, map[string][]byte, error) {
	dir := filepath.Join(filepath.Dir(configPath), "tls")
	paths := map[string]string{"caFile": filepath.Join(dir, "ca.pem"), "certFile": filepath.Join(dir, "server.pem"), "keyFile": filepath.Join(dir, "server-key.pem")}
	caKey := filepath.Join(dir, "ca-key.pem")
	if !copilotSameFilePath(cfg.TLSCertFile, paths["certFile"]) || !copilotSameFilePath(cfg.TLSKeyFile, paths["keyFile"]) || (len(explicitCA) > 0 && explicitCA[0] != "" && !copilotSameFilePath(explicitCA[0], paths["caFile"])) {
		return "", nil, errors.New("expired custom shared receiver TLS must be renewed by its owner; it will not be overwritten")
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", nil, errors.New("owned receiver TLS renewal requires a regular managed directory")
	}
	for _, path := range []string{paths["caFile"], caKey, paths["certFile"], paths["keyFile"]} {
		if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			return "", nil, errors.New("owned receiver TLS renewal requires regular managed certificate and key files")
		}
	}
	caPEM, err := os.ReadFile(paths["caFile"])
	if err != nil {
		return "", nil, errors.New("owned receiver CA is unavailable; automatic CA replacement is disabled")
	}
	caBlock, _ := pem.Decode(caPEM)
	if caBlock == nil || caBlock.Type != "CERTIFICATE" {
		return "", nil, errors.New("owned receiver CA is invalid; automatic CA replacement is disabled")
	}
	ca, err := x509.ParseCertificate(caBlock.Bytes)
	now := time.Now()
	if err != nil || !ca.IsCA || !ca.BasicConstraintsValid || ca.KeyUsage&x509.KeyUsageCertSign == 0 || now.Before(ca.NotBefore) || !ca.NotAfter.After(now.AddDate(1, 0, 1)) || ca.CheckSignatureFrom(ca) != nil {
		return "", nil, errors.New("owned receiver CA cannot safely sign another one-year leaf; CA replacement requires explicit maintenance")
	}
	keyPEM, err := os.ReadFile(caKey)
	if err != nil {
		return "", nil, errors.New("owned receiver CA private key is unavailable")
	}
	keyBlock, _ := pem.Decode(keyPEM)
	if keyBlock == nil {
		return "", nil, errors.New("owned receiver CA private key is invalid")
	}
	key, err := x509.ParsePKCS8PrivateKey(keyBlock.Bytes)
	if err != nil {
		return "", nil, errors.New("owned receiver CA private key is invalid")
	}
	signer, ok := key.(crypto.Signer)
	if !ok {
		return "", nil, errors.New("owned receiver CA private key cannot sign certificates")
	}
	public, err := x509.MarshalPKIXPublicKey(signer.Public())
	if err != nil || !bytes.Equal(public, ca.RawSubjectPublicKeyInfo) {
		return "", nil, errors.New("owned receiver CA private key does not match its certificate")
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, DNSName: host, CurrentTime: leaf.NotAfter.Add(-time.Second)}); err != nil {
		return "", nil, errors.New("expired receiver leaf cannot be verified against its owned CA")
	}
	writes, err := newCopilotCertificates(paths, caKey)
	if err != nil {
		return "", nil, err
	}
	if len(writes) != 2 || writes[paths["certFile"]] == nil || writes[paths["keyFile"]] == nil {
		return "", nil, errors.New("owned receiver leaf renewal attempted to replace its CA; no TLS files were changed")
	}
	pair, err := tls.X509KeyPair(writes[paths["certFile"]], writes[paths["keyFile"]])
	if err != nil {
		return "", nil, errors.New("renewed receiver leaf and key are invalid")
	}
	renewed, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil || renewed.CheckSignatureFrom(ca) != nil {
		return "", nil, errors.New("owned receiver CA changed during renewal; retry the operation")
	}
	if _, err := renewed.Verify(x509.VerifyOptions{Roots: pool, DNSName: host}); err != nil {
		return "", nil, errors.New("renewed receiver leaf cannot be verified")
	}
	return paths["caFile"], writes, nil
}
