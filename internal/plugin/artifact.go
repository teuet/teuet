package plugin

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"syscall"

	"github.com/teuet/teuet/internal/domain"
)

// VerifyCASArtifact acknowledges fleet evidence only after checking its stored
// bytes, content address, and secret scan.
func VerifyCASArtifact(casRoot string, a domain.Artifact) error {
	if casRoot == "" || len(a.SHA256) != 64 || !domain.ValidOID(string(a.SHA256)) ||
		a.CASRef != "cas:sha256:"+string(a.SHA256) || a.Size < 0 {
		return errors.New("invalid CAS address or artifact size")
	}
	if a.SecretScan != domain.ScanClean && a.SecretScan != domain.ScanRedacted {
		return errors.New("artifact lacks a clean or redacted scan")
	}
	root, err := os.OpenRoot(casRoot)
	if err != nil {
		return errors.New("artifact storage unavailable")
	}
	defer root.Close()
	name := string(a.SHA256)
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return errors.New("cannot read CAS object")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != a.Size {
		return errors.New("CAS object is missing or has a different size")
	}
	body, err := io.ReadAll(io.LimitReader(file, a.Size))
	if err != nil || int64(len(body)) != a.Size {
		return errors.New("cannot read declared CAS content")
	}
	var extra [1]byte
	if _, err := file.Read(extra[:]); err != io.EOF {
		return errors.New("CAS object contains additional bytes")
	}
	sum := sha256.Sum256(body)
	if hex.EncodeToString(sum[:]) != name {
		return errors.New("CAS object does not match its digest")
	}
	if _, hit := scanAndRedactSecrets(body); hit {
		return errors.New("CAS object contains unredacted credentials")
	}
	if a.SecretScan == domain.ScanRedacted && !bytes.Contains(body, []byte("[REDACTED]")) {
		return errors.New("CAS object does not match its redaction status")
	}
	return nil
}
