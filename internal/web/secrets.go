package web

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	digestAlgorithm      = "pbkdf2-sha256"
	digestIterations     = 210000
	masterKeyBytes       = 32
	passwordBytes        = 32
	maximumDigestFileLen = 4096
)

const (
	webInitLockFileName = ".web-init.lock"
	webInitLockPoll     = 25 * time.Millisecond
)

// webInitLockWait is the bounded wait for the deployment-local web-init lock.
// It is a variable so tests can shorten the timeout; production keeps it
// long enough for a normal PBKDF2/certificate initialization while still
// failing explicitly instead of hanging behind a stuck process.
var (
	webInitLockWait             = 2 * time.Second
	rotateAtomicWrite           = writePrivateFileAtomic
	rotateGenerateDigest        = GeneratePasswordDigest
	rotateEnsurePrivateFileMode = ensurePrivateFileMode
)

// PasswordDigest is the host-generated verifier mounted read-only into the
// service. The plaintext password is never stored in the service data dir.
type PasswordDigest struct {
	Iterations int
	Salt       []byte
	Hash       []byte
}

func GeneratePassword() (string, error) {
	raw := make([]byte, passwordBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func GeneratePasswordDigest(password string, iterations int) (string, error) {
	if iterations <= 0 {
		iterations = digestIterations
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	hash, err := pbkdf2.Key(sha256.New, password, salt, iterations, 32)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s$%d$%s$%s", digestAlgorithm, iterations,
		base64.StdEncoding.EncodeToString(salt),
		base64.StdEncoding.EncodeToString(hash)), nil
}

// validGeneratedPassword reports whether password is exactly one generated
// admin password: base64url (unpadded) encoding of 32 random bytes.
func validGeneratedPassword(password string) bool {
	if password == "" {
		return false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(password)
	return err == nil && len(decoded) == passwordBytes
}

func ParsePasswordDigest(text string) (PasswordDigest, error) {
	trimmed := strings.TrimSpace(text)
	parts := strings.Split(trimmed, "$")
	if len(parts) != 4 || parts[0] != digestAlgorithm {
		return PasswordDigest{}, errors.New("invalid admin password digest format")
	}
	iterations, err := strconv.Atoi(parts[1])
	if err != nil || iterations < 1 || iterations > 10_000_000 {
		return PasswordDigest{}, errors.New("invalid admin password digest iterations")
	}
	salt, err := base64.StdEncoding.DecodeString(parts[2])
	if err != nil || len(salt) < 16 || len(salt) > 64 {
		return PasswordDigest{}, errors.New("invalid admin password digest salt")
	}
	hash, err := base64.StdEncoding.DecodeString(parts[3])
	if err != nil || len(hash) != 32 {
		return PasswordDigest{}, errors.New("invalid admin password digest hash")
	}
	return PasswordDigest{Iterations: iterations, Salt: salt, Hash: hash}, nil
}

func LoadPasswordDigest(path string) (PasswordDigest, error) {
	raw, err := readLimitedFile(path, maximumDigestFileLen)
	if err != nil {
		return PasswordDigest{}, fmt.Errorf("admin password digest unavailable: %w", err)
	}
	return ParsePasswordDigest(string(raw))
}

func (d PasswordDigest) Verify(password string) bool {
	if d.Iterations <= 0 || len(d.Salt) == 0 || len(d.Hash) != 32 {
		return false
	}
	derived, err := pbkdf2.Key(sha256.New, password, d.Salt, d.Iterations, 32)
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(derived, d.Hash) == 1
}

func secureEqual(a, b string) bool {
	ha := sha256.Sum256([]byte(a))
	hb := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}

func GenerateMasterKey() ([]byte, error) {
	key := make([]byte, masterKeyBytes)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	return key, nil
}

func encodeMasterKey(key []byte) string {
	return base64.StdEncoding.EncodeToString(key) + "\n"
}

// LoadMasterKey accepts a 32-byte raw file or a base64/base64url encoded
// 32-byte key with optional trailing whitespace. Anything else is rejected.
func LoadMasterKey(path string) ([]byte, error) {
	raw, err := readLimitedFile(path, 4096)
	if err != nil {
		return nil, fmt.Errorf("master key unavailable: %w", err)
	}
	if len(raw) == masterKeyBytes {
		return append([]byte(nil), raw...), nil
	}
	trimmed := strings.TrimSpace(string(raw))
	encodings := []*base64.Encoding{
		base64.StdEncoding, base64.RawStdEncoding,
		base64.URLEncoding, base64.RawURLEncoding,
	}
	for _, encoding := range encodings {
		decoded, decodeErr := encoding.DecodeString(trimmed)
		if decodeErr == nil && len(decoded) == masterKeyBytes {
			return decoded, nil
		}
	}
	return nil, errors.New("master key must be 32 bytes")
}

// GenerateAdminCertificate creates a self-signed ECDSA P-256 certificate with
// all loopback names used by the local HTTPS listener plus any explicitly
// configured allowed hosts (IP literals become IP SANs, hostnames become DNS
// SANs). The returned values are PEM-encoded certificate and PKCS#8 private
// key.
func GenerateAdminCertificate(now time.Time, extraHosts ...string) (certPEM, keyPEM []byte, err error) {
	dnsNames, ipAddresses, err := certificateSANs(extraHosts)
	if err != nil {
		return nil, nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return nil, nil, err
	}
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "Multica Runtime Admin", Organization: []string{"Multica Runtime"}},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              dnsNames,
		IPAddresses:           ipAddresses,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM, nil
}

func ValidateAdminCertificate(certPEM []byte, now time.Time) error {
	block, _ := pem.Decode(certPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		return errors.New("admin certificate is not valid PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return errors.New("admin certificate cannot be parsed")
	}
	if now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
		return errors.New("admin certificate is expired or not yet valid")
	}
	loopback := false
	for _, name := range cert.DNSNames {
		if strings.EqualFold(name, "localhost") {
			loopback = true
		}
	}
	for _, ip := range cert.IPAddresses {
		if ip.IsLoopback() {
			loopback = true
		}
	}
	if !loopback {
		return errors.New("admin certificate has no loopback name")
	}
	return nil
}

// InitLayout names the four host directories used by web-init. None of the
// directories need to contain existing files: initialization works on empty
// directories and only fills missing files. Each directory has one purpose so
// a dedicated read-only mount can expose only the files each role needs.
type InitLayout struct {
	HostDir    string // admin-password.txt (never mounted into the service)
	SecretsDir string // web_admin_digest and web_master (mounted at /run/secrets)
	TLSDir     string // admin.crt and admin.key (mounted at /run/web-tls)
	StateDir   string // state.json and its lock file (mounted at /var/lib/multica-web)
}

func (l InitLayout) validate() error {
	dirs := []struct {
		name string
		path string
	}{
		{"host directory", l.HostDir},
		{"secrets directory", l.SecretsDir},
		{"TLS directory", l.TLSDir},
		{"state directory", l.StateDir},
	}
	seen := map[string]string{}
	for _, dir := range dirs {
		if strings.TrimSpace(dir.path) == "" {
			return fmt.Errorf("%s is required", dir.name)
		}
		clean := filepath.Clean(dir.path)
		if other, exists := seen[clean]; exists {
			return fmt.Errorf("%s and %s must be different directories", dir.name, other)
		}
		seen[clean] = dir.name
	}
	return nil
}

type webInitLock struct {
	file *os.File
}

func (l *webInitLock) release() {
	if l == nil || l.file == nil {
		return
	}
	_ = syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	_ = l.file.Close()
}

// acquireWebInitLock takes the deployment-local lock shared by ordinary
// web-init and password rotation. The lock file lives in the host-only
// password directory, is never deleted, and is exempt from pristine checks
// only while it remains an exact regular file.
func acquireWebInitLock(layout InitLayout) (*webInitLock, error) {
	dir := layout.HostDir
	if info, err := os.Lstat(dir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("refusing symlink host directory %s", dir)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("host directory %s is not a directory", dir)
		}
	} else if os.IsNotExist(err) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("host directory %s: %w", dir, err)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return nil, fmt.Errorf("host directory %s: %w", dir, err)
		}
	} else {
		return nil, fmt.Errorf("host directory %s: %w", dir, err)
	}

	path := filepath.Join(dir, webInitLockFileName)
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("refusing symlink web-init lock %s", path)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("refusing non-regular web-init lock %s", path)
		}
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("checking web-init lock %s: %w", path, err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening web-init lock %s: %w", path, err)
	}
	deadline := time.Now().Add(webInitLockWait)
	for {
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			_ = file.Close()
			return nil, fmt.Errorf("locking web-init lock %s: %w", path, err)
		}
		if time.Now().After(deadline) {
			_ = file.Close()
			return nil, fmt.Errorf("another web-init or password rotation is in progress (lock %s is held); retry after it finishes", path)
		}
		time.Sleep(webInitLockPoll)
	}
	if err := ensurePrivateFileMode(path); err != nil {
		_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
		_ = file.Close()
		return nil, fmt.Errorf("web-init lock mode: %w", err)
	}
	return &webInitLock{file: file}, nil
}

func existingRegularFile(path string) (bool, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("refusing symlink %s", path)
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("not a regular file %s", path)
	}
	return true, nil
}

// validateOptionalPAT rejects a multica_pat entry that is not a regular file.
// A directory, symlink or other special entry is deployment content: it is
// never ignored, overwritten or removed.
func validateOptionalPAT(secretsDir string) error {
	path := filepath.Join(secretsDir, RuntimePATSecretName)
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("optional PAT entry %s: %w", path, err)
	}
	if info.Mode().IsRegular() {
		return nil
	}
	kind := "special file"
	if info.Mode()&os.ModeSymlink != 0 {
		kind = "symlink"
	} else if info.IsDir() {
		kind = "directory"
	}
	return fmt.Errorf("optional PAT entry %s must be a regular file, found %s; refusing to initialize, modify or remove it", path, kind)
}

// directoryHasEntries reports whether dir exists and contains any entry other
// than the named optional entries. An ignored name is skipped only when it is
// an exact regular file; directories and symlinks always count as content.
// A missing directory is empty. Directories themselves must be real, never
// symlinks.
func directoryHasEntries(dir string, ignoreNames ...string) (bool, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("refusing symlink directory %s", dir)
	}
	if !info.IsDir() {
		return false, fmt.Errorf("not a directory %s", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		ignored := false
		for _, ignoreName := range ignoreNames {
			if ignoreName != "" && entry.Name() == ignoreName {
				info, infoErr := entry.Info()
				if infoErr == nil && info.Mode().IsRegular() {
					ignored = true
					break
				}
			}
		}
		if ignored {
			continue
		}
		return true, nil
	}
	return false, nil
}

// InitializeSecrets implements web-init. It only fills missing files and
// validates existing ones without replacing them. Credential recovery is
// one-way: a valid original password can recreate a missing digest, but a
// digest alone never recreates the original password and a mismatch/corrupt
// file is never overwritten here. Both files are auto-generated together only
// on a genuinely first initialization (all managed directories empty, ignoring
// the optional multica_pat injection file); an existing deployment missing
// both must be restored from backup or recovered with RotateAdminPassword.
// The original password is persisted before its digest so an interruption can
// be completed by the password-only path. The master key is generated only
// when both the state snapshot and the key are absent: a snapshot without its
// key must be restored from backup, never silently re-keyed.
func InitializeSecrets(cfg Config, layout InitLayout) error {
	cfg = cfg.withDefaults()
	if err := layout.validate(); err != nil {
		return err
	}
	if _, err := parseAllowedHosts(cfg.AllowedHosts); err != nil {
		return err
	}
	lock, err := acquireWebInitLock(layout)
	if err != nil {
		return err
	}
	defer lock.release()
	if err := validateOptionalPAT(layout.SecretsDir); err != nil {
		return err
	}
	passwordPath := filepath.Join(layout.HostDir, "admin-password.txt")
	digestPath := filepath.Join(layout.SecretsDir, "web_admin_digest")
	masterPath := filepath.Join(layout.SecretsDir, "web_master")
	certPath := filepath.Join(layout.TLSDir, "admin.crt")
	keyPath := filepath.Join(layout.TLSDir, "admin.key")
	statePath := filepath.Join(layout.StateDir, "state.json")

	passwordExists, err := existingRegularFile(passwordPath)
	if err != nil {
		return fmt.Errorf("password file: %w", err)
	}
	digestExists, err := existingRegularFile(digestPath)
	if err != nil {
		return fmt.Errorf("digest file: %w", err)
	}
	certExists, err := existingRegularFile(certPath)
	if err != nil {
		return fmt.Errorf("certificate file: %w", err)
	}
	keyExists, err := existingRegularFile(keyPath)
	if err != nil {
		return fmt.Errorf("key file: %w", err)
	}
	masterExists, err := existingRegularFile(masterPath)
	if err != nil {
		return fmt.Errorf("master key file: %w", err)
	}
	snapshotExists, err := existingRegularFile(statePath)
	if err != nil {
		return fmt.Errorf("state snapshot: %w", err)
	}

	var password string
	if passwordExists {
		raw, readErr := readLimitedFile(passwordPath, 1024)
		if readErr != nil {
			return fmt.Errorf("existing admin password file: %w", readErr)
		}
		password = strings.TrimSpace(string(raw))
		if password == "" {
			return errors.New("existing admin password file is empty; restore it from backup or run web-init with --rotate-admin-password to explicitly rotate")
		}
		if !digestExists && !validGeneratedPassword(password) {
			return errors.New("existing admin password file is corrupt: expected a generated 32-byte base64url password; restore it from backup or run web-init with --rotate-admin-password to explicitly rotate")
		}
	}
	var digest PasswordDigest
	if digestExists {
		raw, readErr := readLimitedFile(digestPath, maximumDigestFileLen)
		if readErr != nil {
			return fmt.Errorf("existing admin password digest: %w", readErr)
		}
		digest, err = ParsePasswordDigest(string(raw))
		if err != nil {
			return fmt.Errorf("existing admin password digest is invalid; restore it from backup or run web-init with --rotate-admin-password to explicitly rotate: %w", err)
		}
	}
	if digestExists && !passwordExists {
		return errors.New("admin password digest exists but admin-password.txt is missing; restore the original admin password from backup (the existing service can keep verifying it) or run web-init with --rotate-admin-password to explicitly rotate")
	}
	if passwordExists && digestExists && !digest.Verify(password) {
		return errors.New("existing admin password and digest do not match; restore them from backup or run web-init with --rotate-admin-password to explicitly rotate")
	}

	if certExists != keyExists {
		return errors.New("certificate/key pair is incomplete; restore the missing file from backup instead of overwriting the existing half")
	}
	if certExists {
		certPEM, readErr := readLimitedFile(certPath, 1<<20)
		if readErr != nil {
			return fmt.Errorf("existing certificate: %w", readErr)
		}
		if err := ValidateAdminCertificate(certPEM, cfg.Now()); err != nil {
			return fmt.Errorf("existing certificate is invalid; restore it from backup instead of overwriting it: %w", err)
		}
		if _, err := tls.LoadX509KeyPair(certPath, keyPath); err != nil {
			return fmt.Errorf("existing certificate and key do not form a valid pair; restore them from backup instead of overwriting them: %w", err)
		}
		warnUncoveredAllowedHosts(cfg, certPEM)
	}

	var masterKey []byte
	if masterExists {
		masterKey, err = LoadMasterKey(masterPath)
		if err != nil {
			return fmt.Errorf("existing master key is invalid; restore it from backup instead of overwriting it: %w", err)
		}
	} else if snapshotExists {
		return fmt.Errorf("state snapshot %s exists but master key %s is missing; restore the master key from backup instead of generating a new one", statePath, masterPath)
	}

	if !passwordExists && !digestExists {
		knownDeployment := certExists || keyExists || masterExists || snapshotExists
		if !knownDeployment {
			for _, spec := range []struct {
				dir         string
				ignoreNames []string
			}{
				{layout.HostDir, []string{webInitLockFileName}},
				{layout.SecretsDir, []string{RuntimePATSecretName}},
				{layout.TLSDir, nil},
				{layout.StateDir, nil},
			} {
				hasEntries, dirErr := directoryHasEntries(spec.dir, spec.ignoreNames...)
				if dirErr != nil {
					return fmt.Errorf("checking directory %s: %w", spec.dir, dirErr)
				}
				if hasEntries {
					knownDeployment = true
					break
				}
			}
		}
		if knownDeployment {
			return errors.New("admin password and digest are both missing on an initialized deployment; restore both files from backup or run web-init with --rotate-admin-password to explicitly rotate")
		}
	}

	for _, dir := range []string{layout.HostDir, layout.SecretsDir, layout.TLSDir, layout.StateDir} {
		if err := ensureStrictPrivateDir(dir); err != nil {
			return fmt.Errorf("directory %s: %w", dir, err)
		}
	}

	if passwordExists {
		if err := ensurePrivateFileMode(passwordPath); err != nil {
			return fmt.Errorf("password file: %w", err)
		}
	}
	if digestExists {
		if err := ensurePrivateFileMode(digestPath); err != nil {
			return fmt.Errorf("digest file: %w", err)
		}
	}
	if certExists {
		if err := ensurePrivateFileMode(certPath); err != nil {
			return fmt.Errorf("certificate file: %w", err)
		}
		if err := ensurePrivateFileMode(keyPath); err != nil {
			return fmt.Errorf("key file: %w", err)
		}
	}
	if masterExists {
		if err := ensurePrivateFileMode(masterPath); err != nil {
			return fmt.Errorf("master key file: %w", err)
		}
	}

	switch {
	case !passwordExists && !digestExists:
		generated, genErr := GeneratePassword()
		if genErr != nil {
			return fmt.Errorf("password: %w", genErr)
		}
		// Persist the original password first. If the process is interrupted
		// before the digest is written, a later explicit web-init sees a
		// password-only state and completes the digest from it.
		if err := writePrivateFileCreate(passwordPath, []byte(generated+"\n")); err != nil {
			return fmt.Errorf("password file: %w", err)
		}
		digestText, genErr := GeneratePasswordDigest(generated, digestIterations)
		if genErr != nil {
			return fmt.Errorf("password digest: %w", genErr)
		}
		if err := writePrivateFileCreate(digestPath, []byte(digestText+"\n")); err != nil {
			return fmt.Errorf("digest file: %w", err)
		}
	case passwordExists && !digestExists:
		digestText, genErr := GeneratePasswordDigest(password, digestIterations)
		if genErr != nil {
			return fmt.Errorf("password digest: %w", genErr)
		}
		if err := writePrivateFileCreate(digestPath, []byte(digestText+"\n")); err != nil {
			return fmt.Errorf("digest file: %w", err)
		}
	}

	if !certExists && !keyExists {
		certPEM, keyPEM, genErr := GenerateAdminCertificate(cfg.Now(), cfg.AllowedHosts...)
		if genErr != nil {
			return fmt.Errorf("certificate: %w", genErr)
		}
		if err := writePrivateFileCreate(keyPath, keyPEM); err != nil {
			return fmt.Errorf("key file: %w", err)
		}
		if err := writePrivateFileCreate(certPath, certPEM); err != nil {
			_ = os.Remove(keyPath)
			return fmt.Errorf("certificate file: %w", err)
		}
	}
	if !masterExists {
		generated, genErr := GenerateMasterKey()
		if genErr != nil {
			return fmt.Errorf("master key: %w", genErr)
		}
		masterKey = generated
		if err := writePrivateFileCreate(masterPath, []byte(encodeMasterKey(masterKey))); err != nil {
			return fmt.Errorf("master key file: %w", err)
		}
	}
	for _, path := range []string{passwordPath, digestPath, certPath, keyPath, masterPath} {
		if err := ensurePrivateFileMode(path); err != nil {
			return fmt.Errorf("private file mode: %w", err)
		}
	}
	return nil
}

// RotateAdminCertificate is the explicit certificate reissue path. It replaces
// only admin.crt and admin.key with a fresh pair whose SANs cover loopback plus
// the current MULTICA_WEB_ALLOWED_HOSTS entries; password, digest, master key,
// state and optional PAT files are never touched. Ordinary web-init preserves
// an existing certificate, so deployments that add intranet hosts must invoke
// this path explicitly and then restart the admin service.
func RotateAdminCertificate(cfg Config, layout InitLayout) error {
	cfg = cfg.withDefaults()
	if err := layout.validate(); err != nil {
		return err
	}
	if _, err := parseAllowedHosts(cfg.AllowedHosts); err != nil {
		return err
	}
	lock, err := acquireWebInitLock(layout)
	if err != nil {
		return err
	}
	defer lock.release()
	certPath := filepath.Join(layout.TLSDir, "admin.crt")
	keyPath := filepath.Join(layout.TLSDir, "admin.key")
	for _, path := range []string{certPath, keyPath} {
		if _, err := existingRegularFile(path); err != nil {
			return fmt.Errorf("checking existing %s: %w", path, err)
		}
	}
	keyExists, err := existingRegularFile(keyPath)
	if err != nil {
		return fmt.Errorf("checking existing %s: %w", keyPath, err)
	}
	var previousKey []byte
	if keyExists {
		previousKey, err = readLimitedFile(keyPath, 1<<20)
		if err != nil {
			return fmt.Errorf("reading existing private key %s: %w", keyPath, err)
		}
	}
	if err := ensureStrictPrivateDir(layout.TLSDir); err != nil {
		return fmt.Errorf("TLS directory: %w", err)
	}
	certPEM, keyPEM, err := GenerateAdminCertificate(cfg.Now(), cfg.AllowedHosts...)
	if err != nil {
		return fmt.Errorf("certificate: %w", err)
	}
	if err := writePrivateFileAtomic(keyPath, keyPEM); err != nil {
		return fmt.Errorf("private key file: %w", err)
	}
	if err := writePrivateFileAtomic(certPath, certPEM); err != nil {
		var restoreErr error
		if keyExists {
			restoreErr = writePrivateFileAtomic(keyPath, previousKey)
		} else {
			restoreErr = os.Remove(keyPath)
		}
		if restoreErr != nil {
			return fmt.Errorf("certificate file: %w; additionally failed to restore the previous private key %s: %v", err, keyPath, restoreErr)
		}
		return fmt.Errorf("certificate file: %w (previous private key restored)", err)
	}
	for _, path := range []string{certPath, keyPath} {
		if err := ensurePrivateFileMode(path); err != nil {
			return fmt.Errorf("private file mode: %w", err)
		}
	}
	return nil
}

// RotateAdminPassword is the explicit recovery path for a missing, mismatched
// or corrupt admin credential pair. It atomically replaces only the host
// original password and the mounted digest with a fresh matching pair,
// persisting the password before the digest. Certificates, the master key,
// state, and the optional multica_pat injection point are never modified.
// Rotation prepares only the password and digest directories; it does not
// create or tighten the TLS or state directories. Existing sessions are
// in-memory only, so the operator must restart the
// admin service afterwards for them to be invalidated.
func RotateAdminPassword(cfg Config, layout InitLayout) error {
	cfg = cfg.withDefaults()
	if err := layout.validate(); err != nil {
		return err
	}
	lock, err := acquireWebInitLock(layout)
	if err != nil {
		return err
	}
	defer lock.release()
	passwordPath := filepath.Join(layout.HostDir, "admin-password.txt")
	digestPath := filepath.Join(layout.SecretsDir, "web_admin_digest")
	for _, path := range []string{passwordPath, digestPath} {
		info, err := os.Lstat(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return fmt.Errorf("checking %s: %w", path, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink %s", path)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("refusing non-regular file %s", path)
		}
	}
	// Rotation only owns the password original and digest locations. The TLS
	// and state directories may belong to other roles and must not be created,
	// tightened or otherwise have their metadata changed by rotation.
	for _, dir := range []string{layout.HostDir, layout.SecretsDir} {
		if err := ensureStrictPrivateDir(dir); err != nil {
			return fmt.Errorf("directory %s: %w", dir, err)
		}
	}
	generated, err := GeneratePassword()
	if err != nil {
		return fmt.Errorf("password: %w", err)
	}
	if err := rotateAtomicWrite(passwordPath, []byte(generated+"\n")); err != nil {
		return fmt.Errorf("password file: %w", err)
	}
	digestText, err := rotateGenerateDigest(generated, digestIterations)
	if err != nil {
		return rotationDigestNotUpdatedError("digest generation", err)
	}
	if err := rotateAtomicWrite(digestPath, []byte(digestText+"\n")); err != nil {
		return rotationDigestNotUpdatedError("writing the digest file", err)
	}
	for _, item := range []struct {
		path string
		name string
	}{
		{passwordPath, filepath.Base(passwordPath)},
		{digestPath, filepath.Base(digestPath)},
	} {
		if err := rotateEnsurePrivateFileMode(item.path); err != nil {
			return fmt.Errorf("admin password file and digest file were both replaced and now match, but the final permission check failed for the %s file: %w; fix its permissions to 0600 before restarting the admin service", item.name, err)
		}
	}
	return nil
}

func rotationDigestNotUpdatedError(stage string, cause error) error {
	return fmt.Errorf("admin password file was already replaced, but the digest file was not updated because %s failed: %w; the password file and digest now mismatch and the new password cannot log in for now; rerun web-init --rotate-admin-password to generate and write a fresh matching pair", stage, cause)
}
