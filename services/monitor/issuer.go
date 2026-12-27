package monitor

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/ITG-Labs/sylph/pkg/mtls"
	"github.com/ITG-Labs/sylph/pkg/telemetry"
)

const issuerFile = "collector-ca.pem"

func createIssuer(dir string, now time.Time) ([]byte, error) {
	ca, err := mtls.NewCA("Sylph Collector CA", now)
	if err != nil {
		return nil, err
	}
	key, err := mtls.EncodeKeyPEM(ca.Key)
	if err != nil {
		return nil, err
	}
	file, err := os.OpenFile(filepath.Join(dir, issuerFile), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	_, err = file.Write(append(mtls.EncodeCertPEM(ca.Cert), key...))
	if err := errors.Join(err, file.Sync(), file.Close()); err != nil {
		return nil, err
	}
	parent, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	hash := sha256.Sum256(ca.Cert.Raw)
	return hash[:], errors.Join(parent.Sync(), parent.Close())
}

func loadIssuer(reg *Registry, sylph *x509.Certificate) (*mtls.CA, error) {
	return reg.readIssuer(context.Background(), sylph)
}

func (reg *Registry) Ready(ctx context.Context) error {
	_, err := reg.readIssuer(ctx, nil)
	return err
}

func (reg *Registry) readIssuer(ctx context.Context, sylph *x509.Certificate) (*mtls.CA, error) {
	if err := reg.check(ctx); err != nil {
		return nil, err
	}
	var hash []byte
	if err := reg.db.QueryRowContext(ctx, "SELECT issuer_hash FROM schema_version").Scan(&hash); err != nil {
		return nil, err
	}
	return reg.parseIssuer(hash, sylph)
}

func (reg *Registry) parseIssuer(hash []byte, sylph *x509.Certificate) (*mtls.CA, error) {
	path := filepath.Join(reg.dir, issuerFile)
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > 16384 {
		return nil, errors.New("missing or insecure Collector CA")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cert, err := mtls.ParseCertPEM(data)
	if err != nil {
		return nil, err
	}
	_, rest := pem.Decode(data)
	key, err := mtls.ParseKeyPEM(rest)
	sum := sha256.Sum256(cert.Raw)
	if err != nil || !bytes.Equal(sum[:], hash) || !key.PublicKey.Equal(cert.PublicKey) || !cert.IsCA ||
		cert.CheckSignatureFrom(cert) != nil || sylph != nil && bytes.Equal(cert.RawSubjectPublicKeyInfo, sylph.RawSubjectPublicKeyInfo) ||
		reg.now().Before(cert.NotBefore) || !reg.now().Before(cert.NotAfter) {
		return nil, errors.New("invalid or mismatched Collector CA")
	}
	return &mtls.CA{Cert: cert, Key: key}, nil
}

func (api *API) issue(ctx context.Context, tx *sql.Tx, id Identity, requestID string, pub any, now time.Time) (*x509.Certificate, error) {
	expiry := now.Add(7 * 24 * time.Hour)
	if now.Before(api.issuer.Cert.NotBefore) || expiry.After(api.issuer.Cert.NotAfter) {
		return nil, errors.New("collector CA outside issuance window")
	}
	serial := make([]byte, 16)
	rand.Read(serial)
	serial[0] |= 1
	template := &x509.Certificate{
		Subject: pkix.Name{
			CommonName: id.HostID, SerialNumber: strconv.FormatUint(id.Generation, 10),
			OrganizationalUnit: []string{collector},
		},
		SerialNumber: new(big.Int).SetBytes(serial), NotBefore: now, NotAfter: expiry,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, api.issuer.Cert, pub, api.issuer.Key)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO credentials(serial,host_id,generation,cert_der,request_id,expires_at)
		VALUES(?,?,?,?,NULLIF(?,''),?)`, template.SerialNumber.String(), id.HostID, id.Generation, der, requestID, expiry.Unix()); err != nil {
		return nil, err
	}
	return x509.ParseCertificate(der)
}

func (api *API) credential(cert *x509.Certificate, generation uint64) telemetry.Credential {
	return telemetry.Credential{
		HostID: cert.Subject.CommonName, Generation: generation, ExpiresAt: cert.NotAfter,
		CertPEM: mtls.EncodeCertPEM(cert), IssuerPEM: mtls.EncodeCertPEM(api.issuer.Cert),
	}
}

func (api *API) renew(ctx context.Context, cert *x509.Certificate) (telemetry.Credential, error) {
	id := ctx.Value(identityKey{}).(Identity)
	var result telemetry.Credential
	err := api.reg.transition(ctx, "collector", "renew", &id.HostID, func(tx *sql.Tx, now time.Time) error {
		var valid bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM credentials c JOIN hosts h ON h.id=c.host_id
			WHERE h.id=? AND h.status='active' AND h.generation=? AND c.generation=h.generation
			AND c.serial=? AND c.cert_der=? AND c.revoked_at IS NULL AND c.expires_at>?)`,
			id.HostID, id.Generation, id.Serial, cert.Raw, now.Unix()).Scan(&valid)
		if err != nil {
			return err
		}
		if !valid || !now.Before(cert.NotAfter) {
			return errInactive
		}
		if now.Before(cert.NotAfter.Add(-48 * time.Hour)) {
			return telemetry.ErrRenewTooEarly
		}
		var der []byte
		err = tx.QueryRowContext(ctx, `SELECT cert_der FROM credentials
			WHERE host_id=? AND generation=? AND revoked_at IS NULL AND expires_at>? ORDER BY expires_at DESC LIMIT 1`,
			id.HostID, id.Generation, cert.NotAfter.Unix()).Scan(&der)
		var next *x509.Certificate
		switch {
		case errors.Is(err, sql.ErrNoRows):
			next, err = api.issue(ctx, tx, id, "", cert.PublicKey, now)
		case err == nil:
			next, err = x509.ParseCertificate(der)
		}
		if err != nil {
			return err
		}
		result = api.credential(next, id.Generation)
		return nil
	})
	if err != nil {
		return telemetry.Credential{}, err
	}
	return result, nil
}
