// Package rendercache owns only the program's default rendered-artifact cache.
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
		entry  Entry
		root   *os.Root
		info   fs.FileInfo
		marker fileState
		files  []fileState
	}
	rcErr struct{ error }
)

func doIf(ok bool, fn func()) {
	if ok {
		fn()
	}
}
func check(err error)                 { doIf(err != nil, func() { panic(rcErr{err}) }) }
func must[T any](v T, err error) T    { check(err); return v }
func req(ok bool, f string, a ...any) { doIf(!ok, func() { panic(rcErr{fmt.Errorf(f, a...)}) }) }
func regular(i fs.FileInfo) bool {
	return i != nil && i.Mode().IsRegular() && i.Mode()&os.ModeSymlink == 0
}
func isRealDir(i fs.FileInfo) bool { return i != nil && i.IsDir() && i.Mode()&os.ModeSymlink == 0 }
func hexValid(v string, n int) bool {
	d, e := hex.DecodeString(v)
	return e == nil && len(d) == n && hex.EncodeToString(d) == v
}
func randomNonce() string { b := [16]byte{}; must(rand.Read(b[:])); return hex.EncodeToString(b[:]) }
func catch(errp *error) {
	if r := recover(); r != nil {
		e, ok := r.(rcErr)
		doIf(!ok, func() { panic(r) })
		*errp = e.error
	}
}
func directoryInfo(root *os.Root) (fs.FileInfo, string) {
	f := must(root.Open("."))
	defer f.Close()
	info := must(f.Stat())
	req(info.IsDir(), "cache handle does not name a directory")
	return info, must(nativeDirectoryIdentity(f))
}
func childRoot(parent *os.Root, name string, create bool) (*os.Root, fs.FileInfo) {
	if create {
		err := parent.Mkdir(name, 0o700)
		req(err == nil || errors.Is(err, fs.ErrExist), "%v", err)
	}
	before := must(parent.Lstat(name))
	req(isRealDir(before), "cache directory %q must not be a symlink or non-directory", name)
	root, ok := must(parent.OpenRoot(name)), false
	defer func() { doIf(!ok, func() { root.Close() }) }()
	opened, _ := directoryInfo(root)
	after, e := parent.Lstat(name)
	req(e == nil && after.Mode()&os.ModeSymlink == 0 && os.SameFile(before, opened) && os.SameFile(opened, after), "cache directory %q changed while opening", name)
	ok = true
	return root, opened
}
func openNamespace(create bool) (n *namespace, err error) {
	defer func() { doIf(err != nil && n != nil, func() { n.close(); n = nil }) }()
	defer catch(&err)
	cache := must(filepath.Abs(must(os.UserCacheDir())))
	doIf(create, func() { check(os.MkdirAll(cache, 0o700)) })
	cache = must(filepath.EvalSymlinks(cache))
	n = &namespace{cachePath: cache, directory: filepath.Join(cache, product, "render"), cache: must(os.OpenRoot(cache))}
	n.cacheInfo, _ = directoryInfo(n.cache)
	n.product, n.productInfo = childRoot(n.cache, product, create)
	n.base, n.baseInfo = childRoot(n.product, "render", create)
	check(n.check())
	return n, nil
}
func sameDirectory(parent *os.Root, name string, expected fs.FileInfo) (err error) {
	defer catch(&err)
	cur := must(parent.Lstat(name))
	req(isRealDir(cur) && os.SameFile(cur, expected), "cache directory identity changed: %s", name)
	return nil
}
func (n *namespace) check() (err error) {
	defer catch(&err)
	cur := must(os.Lstat(n.cachePath))
	req(isRealDir(cur) && os.SameFile(cur, n.cacheInfo), "user cache anchor changed")
	return cmp.Or(sameDirectory(n.cache, product, n.productInfo), sameDirectory(n.product, "render", n.baseInfo))
}
func (n *namespace) close() error {
	errs := []error(nil)
	for _, r := range []*os.Root{n.base, n.product, n.cache} {
		doIf(r != nil, func() { errs = append(errs, r.Close()) })
	}
	return errors.Join(errs...)
}
func Create() (s *Store, err error) {
	n, root := (*namespace)(nil), (*os.Root)(nil)
	defer func() {
		if err != nil && s != nil {
			s.Close()
			s = nil
		} else if err != nil {
			doIf(root != nil, func() { root.Close() })
			doIf(n != nil, func() { n.close() })
		}
	}()
	defer catch(&err)
	n, nonce := must(openNamespace(true)), randomNonce()
	name := "chart-" + nonce
	check(n.base.Mkdir(name, 0o700))
	info := fs.FileInfo(nil)
	root, info = childRoot(n.base, name, false)
	_, identity := directoryInfo(root)
	dir := filepath.Join(n.directory, name)
	s = &Store{Directory: dir, ns: n, root: root, info: info, files: map[string]fileState{}, metadata: manifest{SchemaVersion: 1, Product: product, Nonce: nonce, Directory: dir, DirectoryIdentity: identity, CreatedAt: time.Now().UTC().Format(time.RFC3339Nano), Files: []File{}}}
	s.marker = must(s.writeFile(MarkerName, append(must(json.Marshal(s.metadata)), '\n'), nil))
	return s, nil
}
func (s *Store) check() error {
	if s.closed {
		return os.ErrClosed
	}
	return cmp.Or(s.ns.check(), sameDirectory(s.ns.base, filepath.Base(s.Directory), s.info))
}
func verifyFile(root *os.Root, record File, expected fs.FileInfo) (after fs.FileInfo, err error) {
	defer catch(&err)
	before := must(root.Lstat(record.Name))
	req(regular(before) && before.Size() == record.Size && uint32(before.Mode()) == record.Mode && (expected == nil || os.SameFile(before, expected)), "artifact file changed or is not regular: %s", record.Name)
	f := must(openRegular(root, record.Name))
	defer f.Close()
	opened, se := f.Stat()
	req(se == nil && regular(opened) && os.SameFile(before, opened), "artifact file changed while opening: %s", record.Name)
	h := sha256.New()
	count := must(io.Copy(h, io.LimitReader(f, record.Size+1)))
	after, se = f.Stat()
	pathInfo, pe := root.Lstat(record.Name)
	req(se == nil && pe == nil && regular(pathInfo) && os.SameFile(opened, pathInfo) && count == record.Size && after.Size() == record.Size && uint32(after.Mode()) == record.Mode && hex.EncodeToString(h.Sum(nil)) == record.SHA256, "artifact content, mode or identity changed: %s", record.Name)
	return after, nil
}
func (s *Store) writeFile(name string, data []byte, previous *fileState) (st fileState, err error) {
	defer catch(&err)
	check(s.check())
	temp := name
	if previous != nil {
		must(verifyFile(s.root, previous.record, previous.info))
		temp = ".write-" + randomNonce()
	} else {
		_, e := s.root.Lstat(name)
		req(errors.Is(e, fs.ErrNotExist), "artifact destination is not a fresh owned leaf: %s", name)
	}
	f := must(s.root.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600))
	info, infoErr := f.Stat()
	defer func() {
		f.Close()
		cur, e := s.root.Lstat(temp)
		doIf(temp != name && e == nil && regular(cur) && info != nil && os.SameFile(info, cur), func() { _ = s.root.Remove(temp) })
	}()
	check(infoErr)
	must(io.Copy(f, bytes.NewReader(data)))
	check(f.Sync())
	info = must(f.Stat())
	check(cmp.Or(f.Close(), s.check()))
	doIf(previous != nil, func() { must(verifyFile(s.root, previous.record, previous.info)); check(s.root.Rename(temp, name)) })
	sum := sha256.Sum256(data)
	record := File{Name: name, Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:]), Mode: uint32(info.Mode())}
	return fileState{record, must(verifyFile(s.root, record, info))}, nil
}
func (s *Store) Write(name string, data []byte) (err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer catch(&err)
	req(artifactNames[name] && !s.metadata.Sealed && len(data) <= maxFileBytes, "invalid, sealed or oversized render artifact %q", name)
	total := int64(len(data))
	for k, v := range s.files {
		doIf(k != name, func() { total += v.record.Size })
	}
	req(total <= maxTotalBytes, "render artifact inventory exceeds %d bytes", maxTotalBytes)
	var prev *fileState
	if p, ok := s.files[name]; ok {
		prev = &p
	}
	s.files[name] = must(s.writeFile(name, data, prev))
	return nil
}
func namesIn(root *os.Root, limit int) (entries []fs.DirEntry, err error) {
	defer catch(&err)
	f := must(root.Open("."))
	defer f.Close()
	entries, err = f.ReadDir(limit + 1)
	req(err == nil || errors.Is(err, io.EOF), "%v", err)
	req(len(entries) <= limit, "cache directory has more than %d entries", limit)
	return entries, nil
}
func exactNames(root *os.Root, records []File) (err error) {
	defer catch(&err)
	entries, expected := must(namesIn(root, len(artifactNames)+1)), map[string]bool{MarkerName: true}
	for _, r := range records {
		expected[r.Name] = true
	}
	req(len(entries) == len(expected), "cache contains missing or extra files")
	for _, e := range entries {
		info, e2 := root.Lstat(e.Name())
		req(expected[e.Name()] && e2 == nil && regular(info), "cache contains an unowned or nonregular file: %s", e.Name())
	}
	return nil
}
func (s *Store) Seal() (err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer catch(&err)
	check(s.check())
	records := make([]File, 0, len(s.files))
	for _, st := range s.files {
		must(verifyFile(s.root, st.record, st.info))
		records = append(records, st.record)
	}
	slices.SortFunc(records, func(a, b File) int { return strings.Compare(a.Name, b.Name) })
	check(exactNames(s.root, records))
	must(verifyFile(s.root, s.marker.record, s.marker.info))
	doIf(!s.metadata.Sealed, func() {
		sealed := s.metadata
		sealed.Sealed, sealed.Files = true, records
		s.marker, s.metadata = must(s.writeFile(MarkerName, append(must(json.Marshal(sealed)), '\n'), &s.marker)), sealed
	})
	return nil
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
func readManifest(root *os.Root) (result manifest, st fileState, err error) {
	defer catch(&err)
	info, se := root.Lstat(MarkerName)
	req(se == nil && regular(info) && info.Size() > 0 && info.Size() <= maxMarker, "cache ownership marker is missing or not a bounded regular file")
	f := must(openRegular(root, MarkerName))
	defer f.Close()
	opened, se := f.Stat()
	req(se == nil && regular(opened) && os.SameFile(info, opened), "cache marker changed while opening")
	data, re := io.ReadAll(io.LimitReader(f, maxMarker+1))
	req(re == nil && len(data) <= maxMarker, "cache marker is unreadable or exceeds its bound")
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	e, extra := dec.Decode(&result), any(nil)
	req(e == nil, "invalid cache marker: %v", e)
	req(errors.Is(dec.Decode(&extra), io.EOF), "cache marker contains trailing data")
	sum := sha256.Sum256(data)
	record := File{Name: MarkerName, Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:]), Mode: uint32(opened.Mode())}
	return result, fileState{record, must(verifyFile(root, record, opened))}, nil
}
func inspect(n *namespace, name string) (result inspected, err error) {
	result = inspected{entry: Entry{Directory: filepath.Join(n.directory, name)}}
	defer func() { doIf(err != nil && result.root != nil, func() { result.root.Close() }) }()
	defer catch(&err)
	nonce, ok := strings.CutPrefix(name, "chart-")
	req(ok && hexValid(nonce, 16), "directory is not a program-allocated render entry")
	check(n.check())
	result.root, result.info = childRoot(n.base, name, false)
	metadata, marker, e := readManifest(result.root)
	check(e)
	_, identity := directoryInfo(result.root)
	_, tErr := time.Parse(time.RFC3339Nano, metadata.CreatedAt)
	req(metadata.SchemaVersion == 1 && metadata.Product == product && metadata.Sealed && metadata.Nonce == nonce && metadata.Directory == result.entry.Directory && metadata.DirectoryIdentity == identity && tErr == nil && len(metadata.Files) <= len(artifactNames), "cache marker is invalid, unsealed or mismatched")
	seen, total := map[string]bool{}, int64(0)
	for _, r := range metadata.Files {
		req(artifactNames[r.Name] && !seen[r.Name] && r.Size >= 0 && r.Size <= maxFileBytes && hexValid(r.SHA256, sha256.Size), "cache inventory contains an invalid or repeated artifact")
		seen[r.Name], total = true, total+r.Size
		req(total <= maxTotalBytes, "cache inventory exceeds its byte bound")
		result.files = append(result.files, fileState{r, must(verifyFile(result.root, r, nil))})
	}
	check(cmp.Or(exactNames(result.root, metadata.Files), sameDirectory(n.base, name, result.info)))
	result.entry.Owned, result.entry.Files, result.entry.CreatedAt, result.marker = true, metadata.Files, metadata.CreatedAt, marker
	return result, nil
}
func List() (result []Entry, err error) {
	defer catch(&err)
	n, ne := openNamespace(false)
	if errors.Is(ne, fs.ErrNotExist) {
		return []Entry{}, nil
	}
	check(ne)
	defer n.close()
	entries, out := must(namesIn(n.base, maxEntry)), []Entry{}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	for _, entry := range entries {
		value, e := inspect(n, entry.Name())
		doIf(e != nil, func() { value.entry.Reason = e.Error() })
		doIf(e == nil, func() { value.root.Close() })
		out = append(out, value.entry)
	}
	return out, nil
}
func Remove(directory string) (err error) {
	defer catch(&err)
	req(filepath.IsAbs(directory) && filepath.Clean(directory) == directory, "cache removal requires one absolute managed artifact directory")
	n := must(openNamespace(false))
	defer n.close()
	req(filepath.Dir(directory) == n.directory, "refusing to remove a directory outside the default program cache")
	name := filepath.Base(directory)
	value := must(inspect(n, name))
	defer value.root.Close()
	checkPlacement := func() { check(cmp.Or(n.check(), sameDirectory(n.base, name, value.info))) }
	for _, st := range append(value.files, value.marker) {
		checkPlacement()
		must(verifyFile(value.root, st.record, st.info))
		check(value.root.Remove(st.record.Name))
	}
	checkPlacement()
	entries, e := namesIn(value.root, len(artifactNames)+1)
	req(e == nil && len(entries) == 0, "cache directory changed during removal; unlisted entries were preserved")
	check(value.root.Close())
	checkPlacement()
	return n.base.Remove(name)
}
