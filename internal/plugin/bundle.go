package plugin

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"syscall"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
)

// ErrBundleLimits refuses a bundle with too many files or bytes.
var ErrBundleLimits = fmt.Errorf("bundle exceeds %d files or %d bytes: a large file stays where it is and the bundle carries its place, size and sha256",
	domain.MaxBundleFiles, domain.MaxBundleBytes)

type bundleEntry struct {
	file domain.BundleFile
	body []byte
}

// PutBundle stores every regular file below dir as an artifact, then the manifest that names
// them. Nothing is redacted, because what was reviewed must be what is sent: a real secret
// refuses the whole bundle before anything is stored, and the error names every place. File modes and empty
// directories are not part of a bundle.
func PutBundle(casRoot, dir string) (manifest domain.Artifact, files []domain.Artifact, list []domain.BundleFile, err error) {
	store, err := cas.NewLocal(cas.LocalConfig{Root: casRoot})
	if err != nil {
		return manifest, nil, nil, err
	}
	return PutBundleTo(func(artType domain.ArtifactType, body []byte) (domain.Artifact, error) {
		return store.Put(context.Background(), artType, 1, "", body)
	}, dir)
}

// PutBundleTo packs dir like PutBundle, storing each artifact through put.
func PutBundleTo(put func(domain.ArtifactType, []byte) (domain.Artifact, error), dir string) (manifest domain.Artifact, files []domain.Artifact, list []domain.BundleFile, err error) {
	entries, err := readBundleDir(dir)
	if err != nil {
		return manifest, nil, nil, err
	}
	list = bundleList(entries)
	content, err := domain.BundleManifest(list)
	if err != nil {
		return manifest, nil, nil, err
	}
	if hits := bundleHits(entries, domain.SecretHits); len(hits) > 0 {
		return manifest, nil, nil, fmt.Errorf("%w: %s", cas.ErrSecretBlocked, domain.HitList(hits))
	}
	for _, e := range entries {
		stored, err := put(domain.ArtifactOther, e.body)
		if err != nil {
			return manifest, nil, nil, fmt.Errorf("store bundle file %q: %w", e.file.Path, err)
		}
		files = append(files, stored)
	}
	manifest, err = put(domain.ArtifactBundle, bytes.TrimPrefix(content, artifactFrame(domain.ArtifactBundle)))
	if err != nil {
		return domain.Artifact{}, nil, nil, fmt.Errorf("store bundle manifest: %w", err)
	}
	return manifest, files, list, nil
}

// HashDir returns the hash and the list PutBundle would give dir, without scanning or storing.
func HashDir(dir string) (domain.Hash, []domain.BundleFile, error) {
	entries, err := readBundleDir(dir)
	if err != nil {
		return "", nil, err
	}
	list := bundleList(entries)
	hash, err := domain.BundleHash(list)
	if err != nil {
		return "", nil, err
	}
	return hash, list, nil
}

// ReadBundle returns the files of a stored bundle after checking its hash and that its content
// is the canonical manifest.
func ReadBundle(casRoot string, hash domain.Hash) ([]domain.BundleFile, error) {
	store, err := cas.NewLocal(cas.LocalConfig{Root: casRoot})
	if err != nil {
		return nil, err
	}
	return readBundleFrom(func(h domain.Hash) ([]byte, error) {
		return store.Get(context.Background(), h)
	}, hash)
}

func readBundleFrom(read func(domain.Hash) ([]byte, error), hash domain.Hash) ([]domain.BundleFile, error) {
	content, err := read(hash)
	if err != nil {
		return nil, fmt.Errorf("read bundle manifest: %w", err)
	}
	body, framed := bytes.CutPrefix(content, artifactFrame(domain.ArtifactBundle))
	if !framed {
		return nil, errors.New("artifact is not a bundle")
	}
	var list []domain.BundleFile
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("decode bundle manifest: %w", err)
	}
	canonical, err := domain.BundleManifest(list)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(canonical, content) {
		return nil, errors.New("bundle manifest is not canonical")
	}
	var total int64
	for _, f := range list {
		total += f.Size
	}
	if err := checkBundleLimits(len(list), total); err != nil {
		return nil, err
	}
	return list, nil
}

// UnpackBundle writes the files of a stored bundle below dir after checking each content. It
// never overwrites a file; after an error the files already written stay.
func UnpackBundle(casRoot string, hash domain.Hash, dir string) error {
	store, err := cas.NewLocal(cas.LocalConfig{Root: casRoot})
	if err != nil {
		return err
	}
	_, err = UnpackBundleFrom(func(h domain.Hash) ([]byte, error) {
		return store.Get(context.Background(), h)
	}, hash, dir)
	return err
}

// UnpackBundleFrom unpacks a bundle like UnpackBundle, reading each object through read.
func UnpackBundleFrom(read func(domain.Hash) ([]byte, error), hash domain.Hash, dir string) ([]string, error) {
	list, err := readBundleFrom(read, hash)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	paths := make([]string, len(list))
	for i, f := range list {
		content, err := read(f.ArtifactSHA256)
		if err != nil {
			return nil, fmt.Errorf("read bundle file %q: %w", f.Path, err)
		}
		body, framed := bytes.CutPrefix(content, artifactFrame(domain.ArtifactOther))
		if !framed || int64(len(body)) != f.Size || domain.SHA256Hex(body) != f.SHA256 {
			return nil, fmt.Errorf("bundle file %q does not match its manifest", f.Path)
		}
		if err := writeBundleFile(root, f.Path, body); err != nil {
			return nil, fmt.Errorf("write bundle file %q: %w", f.Path, err)
		}
		paths[i] = f.Path
	}
	return paths, nil
}

func writeBundleFile(root *os.Root, name string, body []byte) error {
	if err := root.MkdirAll(path.Dir(name), 0o700); err != nil {
		return err
	}
	file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(body)
	return errors.Join(err, file.Close())
}

// readBundleDir reads the regular files below dir, sorted by path, and refuses anything else.
func readBundleDir(dir string) ([]bundleEntry, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var entries []bundleEntry
	var total int64
	err = fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("bundle path %q is not a regular file", name)
		}
		body, err := readBundleFile(root, name, domain.MaxBundleBytes-total)
		if err != nil {
			return fmt.Errorf("read bundle file %q: %w", name, err)
		}
		total += int64(len(body))
		if err := checkBundleLimits(len(entries)+1, total); err != nil {
			return err
		}
		_, address := cas.Envelope(domain.ArtifactOther, 1, body)
		entries = append(entries, bundleEntry{body: body, file: domain.BundleFile{
			Path: name, Size: int64(len(body)), SHA256: domain.SHA256Hex(body), ArtifactSHA256: address,
		}})
		return nil
	})
	slices.SortFunc(entries, func(a, b bundleEntry) int { return cmp.Compare(a.file.Path, b.file.Path) })
	return entries, err
}

// readBundleFile refuses a file larger than room before reading it. The open file is checked
// because the directory may change during the walk, and a file that grows meanwhile is read only
// one byte past room, enough for the caller to notice.
func readBundleFile(root *os.Root, name string, room int64) ([]byte, error) {
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	if info.Size() > room {
		return nil, ErrBundleLimits
	}
	return io.ReadAll(io.LimitReader(file, room+1))
}

func checkBundleLimits(files int, size int64) error {
	if files <= domain.MaxBundleFiles && size <= domain.MaxBundleBytes {
		return nil
	}
	return ErrBundleLimits
}

// ExposureHits lists what a reviewer must judge before the files below dir leave for an outside
// place.
func ExposureHits(dir string) ([]domain.Hit, error) {
	entries, err := readBundleDir(dir)
	return bundleHits(entries, domain.ExposureHits), err
}

// bundleHits applies find to the names and contents of entries. A file whose own name is a hit is
// called by its number in the sorted list, because a hit never shows the matched text.
func bundleHits(entries []bundleEntry, find func(string, []byte) []domain.Hit) []domain.Hit {
	var hits []domain.Hit
	for i, e := range entries {
		name := e.file.Path
		if inName := find("", []byte(name)); len(inName) > 0 {
			name = fmt.Sprintf("file-%d", i+1)
			for _, h := range inName {
				hits = append(hits, domain.Hit{Place: "name-of-" + name, What: h.What})
			}
		}
		hits = append(hits, find(name, e.body)...)
	}
	return hits
}

func bundleList(entries []bundleEntry) []domain.BundleFile {
	list := make([]domain.BundleFile, len(entries))
	for i, e := range entries {
		list[i] = e.file
	}
	return list
}

func artifactFrame(kind domain.ArtifactType) []byte {
	frame, _ := cas.Envelope(kind, 1, nil)
	return frame
}
