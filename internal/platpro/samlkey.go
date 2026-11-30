package platpro

import (
	"context"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"math/big"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// UnlockEd's SAML signing key is the deployment's own, generated and stored
// the way Hydra keeps its signing keys: created the first time the service
// starts against its database and read from there afterward. No key or
// certificate files are configured, so every state's deployment has a
// different key without anyone handling one.

const (
	// samlKeyBits matches the RSA size platforms commonly require.
	samlKeyBits = 3072
	// samlCertLifetime is how long a generated certificate is valid. The
	// metadata sent to platforms is valid for as long (see identityProvider).
	samlCertLifetime = 10 * 365 * 24 * time.Hour
	// samlKeyInfo separates this key's encryption from any other use of
	// APP_KEY.
	samlKeyInfo = "unlocked-platform-provider SAML signing key v1"
)

// samlSigningKey is a row of provider.lms_saml_signing_keys.
type samlSigningKey struct {
	ID               int64
	Certificate      []byte
	SealedPrivateKey []byte
	NotAfter         time.Time
	Active           bool
}

func (samlSigningKey) TableName() string { return "lms_saml_signing_keys" }

// LoadOrCreateSAMLKey returns the deployment's active SAML signing key,
// generating and storing it if there is none. appKey seals the private key.
// On failure the returned config has no key and says why, for the setup
// page, without database details.
func LoadOrCreateSAMLKey(ctx context.Context, db *gorm.DB, appKey string) (SAMLConfig, error) {
	cfg, err := loadOrCreateSAMLKey(ctx, db, appKey)
	if err != nil {
		problem := "UnlockEd's SAML signing key couldn't be loaded. The provider's log has the details."
		if errors.Is(err, errSAMLKeyUnreadable) {
			problem = "UnlockEd's stored SAML signing key can't be read with this deployment's APP_KEY."
		}
		return SAMLConfig{Problem: problem}, err
	}
	return cfg, nil
}

// errSAMLKeyUnreadable is a stored key that doesn't open with APP_KEY: the
// key changed, or the row was altered.
var errSAMLKeyUnreadable = errors.New("the stored SAML signing key can't be read with this deployment's APP_KEY")

func loadOrCreateSAMLKey(ctx context.Context, db *gorm.DB, appKey string) (SAMLConfig, error) {
	if appKey == "" {
		return SAMLConfig{}, errors.New("APP_KEY is required to protect the SAML signing key")
	}
	if cfg, found, err := loadSAMLKey(ctx, db, appKey); err != nil || found {
		return cfg, err
	}
	row, err := newSAMLKey(appKey, time.Now())
	if err != nil {
		return SAMLConfig{}, err
	}
	// Another instance may have stored one first; its key is then the one
	// used, and this one is discarded.
	err = db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:     []clause.Column{{Name: "active"}},
		TargetWhere: clause.Where{Exprs: []clause.Expression{clause.Expr{SQL: "active"}}},
		DoNothing:   true,
	}).Omit("ID", "CreatedAt").Create(&row).Error
	if err != nil {
		return SAMLConfig{}, fmt.Errorf("store SAML signing key: %w", err)
	}
	cfg, found, err := loadSAMLKey(ctx, db, appKey)
	if err == nil && !found {
		err = errors.New("SAML signing key was not stored")
	}
	return cfg, err
}

func loadSAMLKey(ctx context.Context, db *gorm.DB, appKey string) (SAMLConfig, bool, error) {
	var rows []samlSigningKey
	if err := db.WithContext(ctx).Where("active").Limit(1).Find(&rows).Error; err != nil {
		return SAMLConfig{}, false, fmt.Errorf("read SAML signing key: %w", err)
	}
	if len(rows) == 0 {
		return SAMLConfig{}, false, nil
	}
	cfg, err := openSAMLKey(appKey, rows[0])
	return cfg, err == nil, err
}

// newSAMLKey generates a key and self-signed certificate and seals the key.
func newSAMLKey(appKey string, now time.Time) (samlSigningKey, error) {
	key, err := rsa.GenerateKey(rand.Reader, samlKeyBits)
	if err != nil {
		return samlSigningKey{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return samlSigningKey{}, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{Organization: []string{"Unlocked Labs"}, CommonName: "UnlockEd SAML IdP"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(samlCertLifetime),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return samlSigningKey{}, err
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return samlSigningKey{}, err
	}
	aead, err := samlKeyCipher(appKey)
	if err != nil {
		return samlSigningKey{}, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return samlSigningKey{}, err
	}
	sealed := aead.Seal(nonce, nonce, pkcs8, der)
	return samlSigningKey{Certificate: der, SealedPrivateKey: sealed, NotAfter: tmpl.NotAfter, Active: true}, nil
}

// openSAMLKey unseals a stored key and checks it against its certificate.
func openSAMLKey(appKey string, row samlSigningKey) (SAMLConfig, error) {
	unreadable := errSAMLKeyUnreadable
	aead, err := samlKeyCipher(appKey)
	if err != nil {
		return SAMLConfig{}, err
	}
	if len(row.SealedPrivateKey) < aead.NonceSize() {
		return SAMLConfig{}, unreadable
	}
	nonce, sealed := row.SealedPrivateKey[:aead.NonceSize()], row.SealedPrivateKey[aead.NonceSize():]
	pkcs8, err := aead.Open(nil, nonce, sealed, row.Certificate)
	if err != nil {
		return SAMLConfig{}, unreadable
	}
	key, err := x509.ParsePKCS8PrivateKey(pkcs8)
	if err != nil {
		return SAMLConfig{}, unreadable
	}
	signer, ok := key.(crypto.Signer)
	if !ok {
		return SAMLConfig{}, unreadable
	}
	cert, err := x509.ParseCertificate(row.Certificate)
	if err != nil || !publicKeysEqual(cert.PublicKey, signer.Public()) {
		return SAMLConfig{}, errors.New("the stored SAML certificate doesn't match its key")
	}
	return SAMLConfig{Key: signer, Certificate: cert}, nil
}

// samlKeyCipher is AES-256-GCM under a key derived from APP_KEY.
func samlKeyCipher(appKey string) (cipher.AEAD, error) {
	k, err := hkdf.Key(sha256.New, []byte(appKey), nil, samlKeyInfo, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(k)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}
