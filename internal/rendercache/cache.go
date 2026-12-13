// Package rendercache owns only the program's default rendered-artifact cache.
//
// Crash-recovery contract (aligned with spec/tla/HelmAndRenderCache.tla):
//   - Automatically recoverable by Remove():
//     1. Crash after syncing a verified sealed .write-<32hex> temp manifest in
//        Seal() before atomic Rename to cache-manifest.json.
//     2. Crash during Remove() after replaceManifest commits Deleting=true
//        (whether an orphan verified .write-<32hex> temp manifest remains or
//        some/all listed artifacts have already been unlinked), while
//        cache-manifest.json itself remains intact and verified.
//   - Intentionally fail-closed (List() reports Owned=false; Remove() refuses
//     and preserves entries for manual inspection):
//     1. Crash during Create() while staging a non-"chart-" .stage-<32hex>
//        directory before atomic Rename to chart-<32hex>.
//     2. Crash during Store.Write() before Seal() (unsealed manifest with no
//        sealed temp manifest, or an artifact .write-<32hex> temp file whose
//        bytes are not a verified owned manifest).
//     3. Truncated or corrupted cache-manifest.json.
//     4. Crash after unlinking cache-manifest.json right before final rmdir,
//        leaving a manifest-less empty chart-<32hex> directory.
package rendercache

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	product, MarkerName                              = "argo-workflows-ls", "cache-manifest.json"
	maxFileBytes, maxTotalBytes, maxMarker, maxEntry = 64 * 1024 * 1024, 128 * 1024 * 1024, 64 * 1024, 4096
)

var artifactNames = map[string]bool{"helm.stdout": true, "helm.stderr": true, "render-report.json": true, "rendered.yaml": true}

type (
	File struct {
		Name   string `json:"name"`
		Size   int64  `json:"size"`
		SHA256 string `json:"sha256"`
		Mode   uint32 `json:"mode"`
	}
	Entry struct {
		Directory string `json:"directory"`
		Owned     bool   `json:"owned"`
		Reason    string `json:"reason,omitempty"`
		CreatedAt string `json:"createdAt,omitempty"`
		Files     []File `json:"files,omitempty"`
	}
	manifest struct {
		SchemaVersion     int    `json:"schemaVersion"`
		Product           string `json:"product"`
		Nonce             string `json:"nonce"`
		Directory         string `json:"directory"`
		DirectoryIdentity string `json:"directoryIdentity"`
		CreatedAt         string `json:"createdAt"`
		Sealed            bool   `json:"sealed"`
		Deleting          bool   `json:"deleting,omitempty"`
		Files             []File `json:"files"`
	}
	fileState struct {
		record File
		info   fs.FileInfo
	}
	Store struct {
		Directory string
		mu        sync.Mutex
		ns        *namespace
		root      *os.Root
		info      fs.FileInfo
		metadata  manifest
		marker    fileState
		files     map[string]fileState
		closed    bool
	}
	namespace struct {
		cachePath, directory             string
		cache, product, base             *os.Root
		cacheInfo, productInfo, baseInfo fs.FileInfo
	}
	inspected struct {
		entry    Entry
		metadata manifest
		root     *os.Root
		info     fs.FileInfo
		marker   fileState
		files    []fileState
		temps    []fileState
	}
)

func regular(i fs.FileInfo) bool {
	return i != nil && i.Mode().IsRegular() && i.Mode()&os.ModeSymlink == 0
}
func isRealDir(i fs.FileInfo) bool { return i != nil && i.IsDir() && i.Mode()&os.ModeSymlink == 0 }
func hexValid(v string, n int) bool {
	d, e := hex.DecodeString(v)
	return e == nil && len(d) == n && hex.EncodeToString(d) == v
}
func randomNonce() (string, error) {
	b := [16]byte{}
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
func directoryInfo(root *os.Root) (fs.FileInfo, string, error) {
	f, err := root.Open(".")
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, "", err
	}
	if !info.IsDir() {
		return nil, "", errors.New("cache handle does not name a directory")
	}
	id, err := nativeDirectoryIdentity(f)
	if err != nil {
		return nil, "", err
	}
	return info, id, nil
}
func childRoot(parent *os.Root, name string, create bool) (*os.Root, fs.FileInfo, error) {
	if create {
		if err := parent.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, nil, err
		}
	}
	before, err := parent.Lstat(name)
	if err != nil {
		return nil, nil, err
	}
	if !isRealDir(before) {
		return nil, nil, fmt.Errorf("cache directory %q must not be a symlink or non-directory", name)
	}
	root, err := parent.OpenRoot(name)
	if err != nil {
		return nil, nil, err
	}
	keep := false
	defer func() {
		if !keep {
			root.Close()
		}
	}()
	opened, _, err := directoryInfo(root)
	if err != nil {
		return nil, nil, err
	}
	after, e := parent.Lstat(name)
	if e != nil || after.Mode()&os.ModeSymlink != 0 || !os.SameFile(before, opened) || !os.SameFile(opened, after) {
		return nil, nil, fmt.Errorf("cache directory %q changed while opening", name)
	}
	keep = true
	return root, opened, nil
}
func openNamespace(create bool) (*namespace, error) {
	var ns *namespace
	keep := false
	defer func() {
		if !keep && ns != nil {
			ns.close()
		}
	}()
	userCache, err := os.UserCacheDir()
	if err != nil {
		return nil, err
	}
	cache, err := filepath.Abs(userCache)
	if err != nil {
		return nil, err
	}
	if create {
		if err := os.MkdirAll(cache, 0o700); err != nil {
			return nil, err
		}
	}
	cache, err = filepath.EvalSymlinks(cache)
	if err != nil {
		return nil, err
	}
	cacheRoot, err := os.OpenRoot(cache)
	if err != nil {
		return nil, err
	}
	ns = &namespace{cachePath: cache, directory: filepath.Join(cache, product, "render"), cache: cacheRoot}
	ns.cacheInfo, _, err = directoryInfo(ns.cache)
	if err != nil {
		return nil, err
	}
	ns.product, ns.productInfo, err = childRoot(ns.cache, product, create)
	if err != nil {
		return nil, err
	}
	ns.base, ns.baseInfo, err = childRoot(ns.product, "render", create)
	if err != nil {
		return nil, err
	}
	if err := ns.check(); err != nil {
		return nil, err
	}
	keep = true
	return ns, nil
}
func sameDirectory(parent *os.Root, name string, expected fs.FileInfo) error {
	cur, err := parent.Lstat(name)
	if err != nil {
		return err
	}
	if !isRealDir(cur) || !os.SameFile(cur, expected) {
		return fmt.Errorf("cache directory identity changed: %s", name)
	}
	return nil
}
func (n *namespace) check() error {
	cur, err := os.Lstat(n.cachePath)
	if err != nil {
		return err
	}
	if !isRealDir(cur) || !os.SameFile(cur, n.cacheInfo) {
		return errors.New("user cache anchor changed")
	}
	return cmp.Or(sameDirectory(n.cache, product, n.productInfo), sameDirectory(n.product, "render", n.baseInfo))
}
func (n *namespace) close() error {
	var errs []error
	for _, r := range []*os.Root{n.base, n.product, n.cache} {
		if r != nil {
			errs = append(errs, r.Close())
		}
	}
	return errors.Join(errs...)
}
func Create() (*Store, error) {
	var ns *namespace
	var root *os.Root
	var info fs.FileInfo
	var store *Store
	var stageName string
	staged := false
	published := false
	keep := false
	defer func() {
		if keep {
			return
		}
		if staged && !published && ns != nil {
			if root != nil {
				if store != nil && store.marker.info != nil {
					if _, err := verifyFile(root, store.marker.record, store.marker.info); err == nil {
						_ = root.Remove(MarkerName)
					}
				}
				_ = root.Close()
				root = nil
				if store != nil {
					store.root = nil
				}
			}
			if info != nil && ns.check() == nil && sameDirectory(ns.base, stageName, info) == nil {
				_ = ns.base.Remove(stageName)
			}
		}
		if store != nil {
			if store.root != nil {
				_ = store.root.Close()
			}
			_ = store.ns.close()
			return
		}
		if root != nil {
			_ = root.Close()
		}
		if ns != nil {
			_ = ns.close()
		}
	}()
	var err error
	ns, err = openNamespace(true)
	if err != nil {
		return nil, err
	}
	nonce, err := randomNonce()
	if err != nil {
		return nil, err
	}
	stageNonce, err := randomNonce()
	if err != nil {
		return nil, err
	}
	name := "chart-" + nonce
	stageName = ".stage-" + stageNonce
	if err := ns.base.Mkdir(stageName, 0o700); err != nil {
		return nil, err
	}
	staged = true
	root, info, err = childRoot(ns.base, stageName, false)
	if err != nil {
		return nil, err
	}
	_, identity, err := directoryInfo(root)
	if err != nil {
		return nil, err
	}
	finalDir := filepath.Join(ns.directory, name)
	store = &Store{
		Directory: filepath.Join(ns.directory, stageName),
		ns:        ns,
		root:      root,
		info:      info,
		files:     map[string]fileState{},
		metadata: manifest{
			SchemaVersion:     1,
			Product:           product,
			Nonce:             nonce,
			Directory:         finalDir,
			DirectoryIdentity: identity,
			CreatedAt:         time.Now().UTC().Format(time.RFC3339Nano),
			Files:             []File{},
		},
	}
	raw, err := json.Marshal(store.metadata)
	if err != nil {
		return nil, err
	}
	store.marker, err = store.writeFile(MarkerName, append(raw, '\n'), nil)
	if err != nil {
		return nil, err
	}
	if _, lErr := ns.base.Lstat(name); !errors.Is(lErr, fs.ErrNotExist) {
		return nil, fmt.Errorf("cache destination already exists: %s", name)
	}
	if err := store.check(); err != nil {
		return nil, err
	}
	if err := ns.base.Rename(stageName, name); err != nil {
		return nil, err
	}
	published = true
	store.Directory = finalDir
	if err := store.check(); err != nil {
		return nil, err
	}
	if _, err := verifyFile(store.root, store.marker.record, store.marker.info); err != nil {
		return nil, err
	}
	keep = true
	return store, nil
}
func (s *Store) check() error {
	if s.closed {
		return os.ErrClosed
	}
	return cmp.Or(s.ns.check(), sameDirectory(s.ns.base, filepath.Base(s.Directory), s.info))
}
func verifyFile(root *os.Root, record File, expected fs.FileInfo) (fs.FileInfo, error) {
	before, err := root.Lstat(record.Name)
	if err != nil {
		return nil, err
	}
	if !regular(before) || before.Size() != record.Size || uint32(before.Mode()) != record.Mode || (expected != nil && !os.SameFile(before, expected)) {
		return nil, fmt.Errorf("artifact file changed or is not regular: %s", record.Name)
	}
	f, err := openRegular(root, record.Name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, se := f.Stat()
	if se != nil || !regular(opened) || !os.SameFile(before, opened) {
		return nil, fmt.Errorf("artifact file changed while opening: %s", record.Name)
	}
	h := sha256.New()
	count, err := io.Copy(h, io.LimitReader(f, record.Size+1))
	if err != nil {
		return nil, err
	}
	after, se := f.Stat()
	pathInfo, pe := root.Lstat(record.Name)
	if se != nil || pe != nil || !regular(pathInfo) || !os.SameFile(opened, pathInfo) || count != record.Size || after.Size() != record.Size || uint32(after.Mode()) != record.Mode || hex.EncodeToString(h.Sum(nil)) != record.SHA256 {
		return nil, fmt.Errorf("artifact content, mode or identity changed: %s", record.Name)
	}
	return after, nil
}
func (s *Store) writeFile(name string, data []byte, previous *fileState) (fileState, error) {
	if err := s.check(); err != nil {
		return fileState{}, err
	}
	temp := name
	if previous != nil {
		if _, err := verifyFile(s.root, previous.record, previous.info); err != nil {
			return fileState{}, err
		}
		nonce, err := randomNonce()
		if err != nil {
			return fileState{}, err
		}
		temp = ".write-" + nonce
	} else {
		_, e := s.root.Lstat(name)
		if !errors.Is(e, fs.ErrNotExist) {
			return fileState{}, fmt.Errorf("artifact destination is not a fresh owned leaf: %s", name)
		}
	}
	f, err := s.root.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fileState{}, err
	}
	info, infoErr := f.Stat()
	committed := false
	defer func() {
		f.Close()
		if temp != name || !committed {
			cur, e := s.root.Lstat(temp)
			if e == nil && regular(cur) && info != nil && os.SameFile(info, cur) {
				_ = s.root.Remove(temp)
			}
		}
	}()
	if infoErr != nil {
		return fileState{}, infoErr
	}
	if _, err := io.Copy(f, bytes.NewReader(data)); err != nil {
		return fileState{}, err
	}
	if err := f.Sync(); err != nil {
		return fileState{}, err
	}
	info, err = f.Stat()
	if err != nil {
		return fileState{}, err
	}
	if err := cmp.Or(f.Close(), s.check()); err != nil {
		return fileState{}, err
	}
	sum := sha256.Sum256(data)
	sumHex := hex.EncodeToString(sum[:])
	if previous != nil {
		if _, err := verifyFile(s.root, previous.record, previous.info); err != nil {
			return fileState{}, err
		}
		tempRecord := File{Name: temp, Size: int64(len(data)), SHA256: sumHex, Mode: uint32(info.Mode())}
		if _, err := verifyFile(s.root, tempRecord, info); err != nil {
			return fileState{}, err
		}
		if err := s.root.Rename(temp, name); err != nil {
			return fileState{}, err
		}
	}
	record := File{Name: name, Size: int64(len(data)), SHA256: sumHex, Mode: uint32(info.Mode())}
	verified, err := verifyFile(s.root, record, info)
	if err != nil {
		return fileState{}, err
	}
	committed = true
	return fileState{record, verified}, nil
}
func (s *Store) Write(name string, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !artifactNames[name] || s.metadata.Sealed || len(data) > maxFileBytes {
		return fmt.Errorf("invalid, sealed or oversized render artifact %q", name)
	}
	total := int64(len(data))
	for k, v := range s.files {
		if k != name {
			total += v.record.Size
		}
	}
	if total > maxTotalBytes {
		return fmt.Errorf("render artifact inventory exceeds %d bytes", maxTotalBytes)
	}
	var prev *fileState
	if p, ok := s.files[name]; ok {
		prev = &p
	}
	st, err := s.writeFile(name, data, prev)
	if err != nil {
		return err
	}
	s.files[name] = st
	return nil
}
func namesIn(root *os.Root, limit int) ([]fs.DirEntry, error) {
	f, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	entries, err := f.ReadDir(limit + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(entries) > limit {
		return nil, fmt.Errorf("cache directory has more than %d entries", limit)
	}
	return entries, nil
}
func exactNames(root *os.Root, records []File) error {
	entries, err := namesIn(root, len(artifactNames)+1)
	if err != nil {
		return err
	}
	expected := map[string]bool{MarkerName: true}
	for _, r := range records {
		expected[r.Name] = true
	}
	if len(entries) != len(expected) {
		return errors.New("cache contains missing or extra files")
	}
	for _, e := range entries {
		info, e2 := root.Lstat(e.Name())
		if !expected[e.Name()] || e2 != nil || !regular(info) {
			return fmt.Errorf("cache contains an unowned or nonregular file: %s", e.Name())
		}
	}
	return nil
}
func (s *Store) Seal() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(); err != nil {
		return err
	}
	records := make([]File, 0, len(s.files))
	for _, st := range s.files {
		if _, err := verifyFile(s.root, st.record, st.info); err != nil {
			return err
		}
		records = append(records, st.record)
	}
	slices.SortFunc(records, func(a, b File) int { return strings.Compare(a.Name, b.Name) })
	if err := exactNames(s.root, records); err != nil {
		return err
	}
	if _, err := verifyFile(s.root, s.marker.record, s.marker.info); err != nil {
		return err
	}
	if !s.metadata.Sealed {
		sealed := s.metadata
		sealed.Sealed, sealed.Files = true, records
		raw, err := json.Marshal(sealed)
		if err != nil {
			return err
		}
		marker, err := s.writeFile(MarkerName, append(raw, '\n'), &s.marker)
		if err != nil {
			return err
		}
		s.marker, s.metadata = marker, sealed
	}
	return nil
}
func (s *Store) Read(name string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(); err != nil {
		return nil, err
	}
	st, ok := s.files[name]
	if !ok {
		return nil, fmt.Errorf("artifact %q has not been written to this cache store", name)
	}
	if _, err := verifyFile(s.root, st.record, st.info); err != nil {
		return nil, err
	}
	f, err := openRegular(s.root, name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !regular(opened) || !os.SameFile(st.info, opened) || opened.Size() != st.record.Size {
		return nil, fmt.Errorf("artifact file changed while reading: %s", name)
	}
	data, err := io.ReadAll(io.LimitReader(f, st.record.Size+1))
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	if int64(len(data)) != st.record.Size || hex.EncodeToString(sum[:]) != st.record.SHA256 {
		return nil, fmt.Errorf("artifact content changed while reading: %s", name)
	}
	if err := s.check(); err != nil {
		return nil, err
	}
	if _, err := verifyFile(s.root, st.record, st.info); err != nil {
		return nil, err
	}
	return data, nil
}
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	return errors.Join(s.root.Close(), s.ns.close())
}
func readManifestFile(root *os.Root, fileName string) (manifest, fileState, error) {
	info, se := root.Lstat(fileName)
	if se != nil || !regular(info) || info.Size() <= 0 || info.Size() > maxMarker {
		return manifest{}, fileState{}, errors.New("cache ownership marker is missing or not a bounded regular file")
	}
	f, err := openRegular(root, fileName)
	if err != nil {
		return manifest{}, fileState{}, err
	}
	defer f.Close()
	opened, se := f.Stat()
	if se != nil || !regular(opened) || !os.SameFile(info, opened) {
		return manifest{}, fileState{}, errors.New("cache marker changed while opening")
	}
	data, re := io.ReadAll(io.LimitReader(f, maxMarker+1))
	if re != nil || len(data) > maxMarker {
		return manifest{}, fileState{}, errors.New("cache marker is unreadable or exceeds its bound")
	}
	var result manifest
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if e := dec.Decode(&result); e != nil {
		return manifest{}, fileState{}, fmt.Errorf("invalid cache marker: %v", e)
	}
	var extra any
	if !errors.Is(dec.Decode(&extra), io.EOF) {
		return manifest{}, fileState{}, errors.New("cache marker contains trailing data")
	}
	sum := sha256.Sum256(data)
	record := File{Name: fileName, Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:]), Mode: uint32(opened.Mode())}
	verified, err := verifyFile(root, record, opened)
	if err != nil {
		return manifest{}, fileState{}, err
	}
	return result, fileState{record, verified}, nil
}
func readManifest(root *os.Root) (manifest, fileState, error) {
	return readManifestFile(root, MarkerName)
}
func isOwnedTempManifest(root *os.Root, entryName, nonce, dir, identity string) (manifest, fileState, bool) {
	tempNonce, ok := strings.CutPrefix(entryName, ".write-")
	if !ok || !hexValid(tempNonce, 16) {
		return manifest{}, fileState{}, false
	}
	m, st, err := readManifestFile(root, entryName)
	if err != nil {
		return manifest{}, fileState{}, false
	}
	if _, tErr := time.Parse(time.RFC3339Nano, m.CreatedAt); tErr != nil {
		return manifest{}, fileState{}, false
	}
	if m.SchemaVersion != 1 || m.Product != product || m.Nonce != nonce || m.Directory != dir || m.DirectoryIdentity != identity || len(m.Files) > len(artifactNames) {
		return manifest{}, fileState{}, false
	}
	return m, st, true
}
func replaceManifest(n *namespace, name string, root *os.Root, dirInfo fs.FileInfo, prev fileState, next manifest) (fileState, error) {
	checkPlacement := func() error {
		return cmp.Or(n.check(), sameDirectory(n.base, name, dirInfo))
	}
	if err := checkPlacement(); err != nil {
		return fileState{}, err
	}
	if _, err := verifyFile(root, prev.record, prev.info); err != nil {
		return fileState{}, err
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return fileState{}, err
	}
	data := append(raw, '\n')
	nonce, err := randomNonce()
	if err != nil {
		return fileState{}, err
	}
	temp := ".write-" + nonce
	f, err := root.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fileState{}, err
	}
	info, infoErr := f.Stat()
	committed := false
	defer func() {
		f.Close()
		if !committed {
			cur, e := root.Lstat(temp)
			if e == nil && regular(cur) && info != nil && os.SameFile(info, cur) {
				_ = root.Remove(temp)
			}
		}
	}()
	if infoErr != nil {
		return fileState{}, infoErr
	}
	if _, err := io.Copy(f, bytes.NewReader(data)); err != nil {
		return fileState{}, err
	}
	if err := f.Sync(); err != nil {
		return fileState{}, err
	}
	info, err = f.Stat()
	if err != nil {
		return fileState{}, err
	}
	if err := cmp.Or(f.Close(), checkPlacement()); err != nil {
		return fileState{}, err
	}
	sum := sha256.Sum256(data)
	sumHex := hex.EncodeToString(sum[:])
	if _, err := verifyFile(root, prev.record, prev.info); err != nil {
		return fileState{}, err
	}
	tempRecord := File{Name: temp, Size: int64(len(data)), SHA256: sumHex, Mode: uint32(info.Mode())}
	if _, err := verifyFile(root, tempRecord, info); err != nil {
		return fileState{}, err
	}
	if err := root.Rename(temp, MarkerName); err != nil {
		return fileState{}, err
	}
	record := File{Name: MarkerName, Size: int64(len(data)), SHA256: sumHex, Mode: uint32(info.Mode())}
	verified, err := verifyFile(root, record, info)
	if err != nil {
		return fileState{}, err
	}
	committed = true
	return fileState{record, verified}, nil
}
func inspect(n *namespace, name string) (inspected, error) {
	result := inspected{entry: Entry{Directory: filepath.Join(n.directory, name)}}
	keep := false
	defer func() {
		if !keep && result.root != nil {
			result.root.Close()
		}
	}()
	nonce, ok := strings.CutPrefix(name, "chart-")
	if !ok || !hexValid(nonce, 16) {
		return result, errors.New("directory is not a program-allocated render entry")
	}
	if err := n.check(); err != nil {
		return result, err
	}
	var err error
	result.root, result.info, err = childRoot(n.base, name, false)
	if err != nil {
		return result, err
	}
	_, identity, err := directoryInfo(result.root)
	if err != nil {
		return result, err
	}
	entries, err := namesIn(result.root, len(artifactNames)+4)
	if err != nil {
		return result, err
	}
	metadata, marker, err := readManifest(result.root)
	if err != nil {
		return result, err
	}
	_, tErr := time.Parse(time.RFC3339Nano, metadata.CreatedAt)
	if metadata.SchemaVersion != 1 || metadata.Product != product || metadata.Nonce != nonce || metadata.Directory != result.entry.Directory || metadata.DirectoryIdentity != identity || tErr != nil || len(metadata.Files) > len(artifactNames) {
		return result, errors.New("cache marker is invalid, unsealed or mismatched")
	}
	// Classify owned orphan manifest temp files (from crash during Seal or Remove atomic rename).
	tempFiles := map[string]bool{}
	var sealedTemp *manifest
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".write-") {
			tm, st, valid := isOwnedTempManifest(result.root, e.Name(), nonce, result.entry.Directory, identity)
			if !valid {
				return result, fmt.Errorf("cache contains an unowned or nonregular file: %s", e.Name())
			}
			tempFiles[e.Name()] = true
			result.temps = append(result.temps, st)
			if tm.Sealed && sealedTemp == nil {
				tmCopy := tm
				sealedTemp = &tmCopy
			}
		}
	}
	effective := metadata
	if !metadata.Sealed {
		if sealedTemp == nil {
			return result, errors.New("cache marker is invalid, unsealed or mismatched")
		}
		effective = *sealedTemp
	}
	seen, total := map[string]bool{}, int64(0)
	presentArtifacts := map[string]bool{}
	for _, r := range effective.Files {
		if !artifactNames[r.Name] || seen[r.Name] || r.Size < 0 || r.Size > maxFileBytes || !hexValid(r.SHA256, sha256.Size) {
			return result, errors.New("cache inventory contains an invalid or repeated artifact")
		}
		seen[r.Name], total = true, total+r.Size
		if total > maxTotalBytes {
			return result, errors.New("cache inventory exceeds its byte bound")
		}
		verified, vErr := verifyFile(result.root, r, nil)
		if vErr != nil {
			if effective.Deleting && errors.Is(vErr, fs.ErrNotExist) {
				continue
			}
			return result, vErr
		}
		presentArtifacts[r.Name] = true
		result.files = append(result.files, fileState{r, verified})
	}
	if _, err := verifyFile(result.root, marker.record, marker.info); err != nil {
		return result, err
	}
	// Verify every entry in the directory is either MarkerName, an owned verified temp manifest, or a verified listed artifact.
	entriesAfter, err := namesIn(result.root, len(artifactNames)+len(tempFiles)+1)
	if err != nil {
		return result, err
	}
	expectedCount := 1 + len(presentArtifacts) + len(tempFiles)
	if len(entriesAfter) != expectedCount {
		return result, errors.New("cache contains missing or extra files")
	}
	for _, e := range entriesAfter {
		en := e.Name()
		if en != MarkerName && !presentArtifacts[en] && !tempFiles[en] {
			return result, fmt.Errorf("cache contains an unowned or nonregular file: %s", en)
		}
		info, e2 := result.root.Lstat(en)
		if e2 != nil || !regular(info) {
			return result, fmt.Errorf("cache contains an unowned or nonregular file: %s", en)
		}
	}
	if err := cmp.Or(n.check(), sameDirectory(n.base, name, result.info)); err != nil {
		return result, err
	}
	result.metadata = effective
	result.entry.Owned, result.entry.Files, result.entry.CreatedAt, result.marker = true, effective.Files, effective.CreatedAt, marker
	keep = true
	return result, nil
}
func List() ([]Entry, error) {
	n, ne := openNamespace(false)
	if errors.Is(ne, fs.ErrNotExist) {
		return []Entry{}, nil
	}
	if ne != nil {
		return nil, ne
	}
	defer n.close()
	entries, err := namesIn(n.base, maxEntry)
	if err != nil {
		return nil, err
	}
	out := []Entry{}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	for _, entry := range entries {
		value, e := inspect(n, entry.Name())
		if e != nil {
			value.entry.Reason = e.Error()
		} else {
			value.root.Close()
		}
		out = append(out, value.entry)
	}
	return out, nil
}
func Remove(directory string) error {
	if !filepath.IsAbs(directory) || filepath.Clean(directory) != directory {
		return errors.New("cache removal requires one absolute managed artifact directory")
	}
	n, err := openNamespace(false)
	if err != nil {
		return err
	}
	defer n.close()
	if filepath.Dir(directory) != n.directory {
		return errors.New("refusing to remove a directory outside the default program cache")
	}
	name := filepath.Base(directory)
	value, err := inspect(n, name)
	if err != nil {
		return err
	}
	defer value.root.Close()
	checkPlacement := func() error {
		return cmp.Or(n.check(), sameDirectory(n.base, name, value.info))
	}
	if !value.metadata.Deleting {
		deleting := value.metadata
		deleting.Sealed = true
		deleting.Deleting = true
		updated, err := replaceManifest(n, name, value.root, value.info, value.marker, deleting)
		if err != nil {
			return err
		}
		value.marker = updated
		value.metadata = deleting
	}
	toRemove := make([]fileState, 0, len(value.temps)+len(value.files)+1)
	toRemove = append(toRemove, value.temps...)
	toRemove = append(toRemove, value.files...)
	toRemove = append(toRemove, value.marker)
	for _, st := range toRemove {
		if err := checkPlacement(); err != nil {
			return err
		}
		if _, err := verifyFile(value.root, st.record, st.info); err != nil {
			return err
		}
		if err := value.root.Remove(st.record.Name); err != nil {
			return err
		}
	}
	if err := checkPlacement(); err != nil {
		return err
	}
	entries, e := namesIn(value.root, len(artifactNames)+1)
	if e != nil || len(entries) != 0 {
		return errors.New("cache directory changed during removal; unlisted entries were preserved")
	}
	if err := value.root.Close(); err != nil {
		return err
	}
	if err := checkPlacement(); err != nil {
		return err
	}
	return n.base.Remove(name)
}
