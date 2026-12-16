// Copyright IBM Corp. 2013, 2025
// SPDX-License-Identifier: MPL-2.0

package commonsteps

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/hashicorp/packer-plugin-sdk/multistep"
	packersdk "github.com/hashicorp/packer-plugin-sdk/packer"
)

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func writeFile(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.WriteFile(path, b, 0644); err != nil {
		t.Fatal(err)
	}
}

func gzipBytes(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	_, err := w.Write(b)
	if err == nil {
		err = w.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func zipBytes(t *testing.T, name string, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	f, err := w.Create(name)
	if err == nil {
		_, err = f.Write(b)
	}
	if err == nil {
		err = w.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func tarBytes(t *testing.T, name string, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	err := w.WriteHeader(&tar.Header{Name: name, Mode: 0644, Size: int64(len(b))})
	if err == nil {
		_, err = w.Write(b)
	}
	if err == nil {
		err = w.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// listCachedFiles lists dir, sorted, without the base name the cached files
// share, e.g. ".iso", ".iso.gz", ".iso.lock".
func listCachedFiles(t *testing.T, dir string) []string {
	var files []string
	for _, f := range listFiles(t, dir) {
		if i := strings.Index(f, "."); i >= 0 {
			f = f[i:]
		}
		files = append(files, f)
	}
	return files
}

// compressedEnv is what a test case's runs share.
type compressedEnv struct {
	dir string // scratch dir for local sources and target paths
	iso string // result of the last successful run
}

func TestStepDownload_compressed(t *testing.T) {
	// Files served over HTTP, plus a SHA256SUMS for the gz archive.
	iso := []byte("packer compressed iso fixture\n")
	gz := gzipBytes(t, iso)
	served := map[string][]byte{
		"disk.iso":        iso,
		"disk.iso.gz":     gz,
		"disk.iso.zip":    zipBytes(t, "disk.iso", iso),
		"disk.iso.tar.gz": gzipBytes(t, tarBytes(t, "disk.iso", iso)),
	}
	srvrDir := createTempDir(t)
	defer os.RemoveAll(srvrDir)
	cs := map[string]string{}
	for name, b := range served {
		sum := sha256.Sum256(b)
		cs[name] = "sha256:" + hex.EncodeToString(sum[:])
		writeFile(t, filepath.Join(srvrDir, name), b)
	}
	// Only the archive: go-getter would also match a "disk.iso" line against
	// "disk.iso.gz", as it falls back to a substring match.
	writeFile(t, filepath.Join(srvrDir, "SHA256SUMS"),
		[]byte(fmt.Sprintf("%s  disk.iso.gz\n", strings.TrimPrefix(cs["disk.iso.gz"], "sha256:"))))

	// fields mirror StepDownload's; "{srvr}" and "{dir}" are substituted.
	type fields struct {
		Url        []string
		Checksum   string
		TargetPath string
	}
	// run is one StepDownload.Run, i.e. one Packer build.
	type run struct {
		before        func(t *testing.T, e *compressedEnv)
		want          multistep.StepAction
		wantISO       []byte   // nil to skip
		wantDownloads int      // GETs of /disk.iso* so far, 0 to skip
		wantReused    bool     // previous decompression reused
		wantFiles     []string // files next to the ISO, see listCachedFiles
	}
	type test struct {
		name   string
		fields fields
		runs   []run
	}

	gzFiles := []string{".iso", ".iso.decompressed", ".iso.gz", ".iso.lock"}
	first := run{want: multistep.ActionContinue, wantISO: iso, wantDownloads: 1, wantFiles: gzFiles}
	localFiles := []string{".iso", ".iso.decompressed", ".iso.lock"}
	cached := run{want: multistep.ActionContinue, wantISO: iso, wantDownloads: 1, wantReused: true, wantFiles: gzFiles}
	tests := []test{
		{"checksum file",
			fields{Url: []string{"{srvr}/disk.iso.gz"}, Checksum: "file:{srvr}/SHA256SUMS"},
			[]run{first, cached},
		},
		{"bad checksum removes the archive",
			fields{Url: []string{"{srvr}/disk.iso.gz"}, Checksum: cs["disk.iso"]},
			[]run{
				{want: multistep.ActionHalt, wantDownloads: 1, wantFiles: []string{".iso.lock"}},
			},
		},
		// Without a checksum nothing can tell a cached archive is current
		// (e.g. a rolling "latest" URL), so compressed sources keep the
		// previous always-fresh behaviour.
		{"no checksum - plain",
			fields{Url: []string{"{srvr}/disk.iso"}},
			[]run{
				{want: multistep.ActionContinue, wantISO: iso, wantDownloads: 1, wantFiles: []string{".iso", ".iso.lock"}},
				{want: multistep.ActionContinue, wantISO: iso, wantDownloads: 1, wantFiles: []string{".iso", ".iso.lock"}},
			},
		},
		{"no checksum - compressed is always downloaded",
			fields{Url: []string{"{srvr}/disk.iso.gz"}},
			[]run{first, {want: multistep.ActionContinue, wantISO: iso, wantDownloads: 2, wantFiles: gzFiles}},
		},
		{"local source is used in place and never modified",
			fields{Url: []string{"{dir}/local.iso.gz"}},
			[]run{
				{
					before: func(t *testing.T, e *compressedEnv) { writeFile(t, filepath.Join(e.dir, "local.iso.gz"), gz) },
					want:   multistep.ActionContinue, wantISO: iso, wantFiles: localFiles,
				},
				{want: multistep.ActionContinue, wantISO: iso, wantReused: true, wantFiles: localFiles},
				// Concatenated gzip streams decompress to concatenated content.
				{
					before: func(t *testing.T, e *compressedEnv) {
						writeFile(t, filepath.Join(e.dir, "local.iso.gz"), append(append([]byte{}, gz...), gz...))
					},
					want: multistep.ActionContinue, wantISO: append(append([]byte{}, iso...), iso...), wantFiles: localFiles,
				},
				{
					before: func(t *testing.T, e *compressedEnv) {
						writeFile(t, filepath.Join(e.dir, "local.iso.gz"), []byte("not gzip"))
					},
					want: multistep.ActionHalt, wantFiles: []string{".iso", ".iso.lock"},
				},
			},
		},
		{"modified ISO is restored from the cached archive",
			fields{Url: []string{"{srvr}/disk.iso.gz"}, Checksum: cs["disk.iso.gz"]},
			[]run{
				first,
				{
					before: func(t *testing.T, e *compressedEnv) { writeFile(t, e.iso, []byte("modified")) },
					want:   multistep.ActionContinue, wantISO: iso, wantDownloads: 1, wantFiles: gzFiles,
				},
			},
		},
		// vsphere's local_cache_overwrite relies on this.
		{"deleted ISO forces a new download",
			fields{Url: []string{"{srvr}/disk.iso.gz"}, Checksum: cs["disk.iso.gz"]},
			[]run{
				first,
				{
					before: func(t *testing.T, e *compressedEnv) {
						if err := os.Remove(e.iso); err != nil {
							t.Fatal(err)
						}
					},
					want: multistep.ActionContinue, wantISO: iso, wantDownloads: 2, wantFiles: gzFiles,
				},
			},
		},
		// The checksum can change while the cache path doesn't (a "latest"
		// image with a file: checksum, or a fixed iso_target_path). go-getter
		// resumes into the stale archive, so it must be replaced instead.
		{"stale cached archive is replaced",
			fields{Url: []string{"{srvr}/disk.iso.gz"}, Checksum: cs["disk.iso.gz"]},
			[]run{
				first,
				{
					before: func(t *testing.T, e *compressedEnv) { writeFile(t, e.iso+".gz", []byte("older")) },
					// The resumed download, then the fresh one.
					want: multistep.ActionContinue, wantISO: iso, wantDownloads: 3, wantFiles: gzFiles,
				},
			},
		},
		// A checksum-valid archive that can't be decompressed must not be kept.
		{"undecompressible archive is not kept",
			fields{Url: []string{"{srvr}/disk.iso.zip?archive=gz"}, Checksum: cs["disk.iso.zip"]},
			[]run{
				{want: multistep.ActionHalt, wantDownloads: 1, wantFiles: []string{".iso.lock"}},
			},
		},
		// The lock isn't taken when the target's directory doesn't exist yet
		// (pre-existing behaviour, same for uncompressed sources).
		{"target path",
			fields{Url: []string{"{srvr}/disk.iso.tar.gz"}, Checksum: cs["disk.iso.tar.gz"], TargetPath: "{dir}/out/my.iso"},
			[]run{
				{want: multistep.ActionContinue, wantISO: iso, wantDownloads: 1, wantFiles: []string{".iso", ".iso.decompressed", ".iso.tar.gz"}},
			},
		},
		{"compressed mirror missing - plain mirror used",
			fields{Url: []string{"{srvr}/missing.iso.gz", "{srvr}/disk.iso"}, Checksum: cs["disk.iso"]},
			[]run{
				{want: multistep.ActionContinue, wantISO: iso, wantDownloads: 1, wantFiles: []string{".iso", ".iso.lock"}},
			},
		},
		{"plain mirror missing - compressed mirror used",
			fields{Url: []string{"{srvr}/missing.iso", "{srvr}/disk.iso.zip"}, Checksum: cs["disk.iso.zip"]},
			[]run{
				{want: multistep.ActionContinue, wantISO: iso, wantDownloads: 1, wantFiles: []string{".iso", ".iso.decompressed", ".iso.lock", ".iso.zip"}},
			},
		},
		{"archive=false keeps the file as downloaded",
			fields{Url: []string{"{srvr}/disk.iso.gz?archive=false"}, Checksum: cs["disk.iso.gz"]},
			[]run{
				{want: multistep.ActionContinue, wantISO: gz, wantDownloads: 1, wantFiles: []string{".iso", ".iso.lock"}},
			},
		},
	}
	for _, ext := range []string{"gz", "zip", "tar.gz"} {
		files := []string{".iso", ".iso." + ext, ".iso.decompressed", ".iso.lock"}
		sort.Strings(files)
		tests = append(tests, test{
			ext + " is downloaded and decompressed once",
			fields{Url: []string{"{srvr}/disk.iso." + ext}, Checksum: cs["disk.iso."+ext]},
			[]run{
				{want: multistep.ActionContinue, wantISO: iso, wantDownloads: 1, wantFiles: files},
				{want: multistep.ActionContinue, wantISO: iso, wantDownloads: 1, wantReused: true, wantFiles: files},
			},
		})
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var downloads atomic.Int32
			fs := http.FileServer(http.Dir(srvrDir))
			srvr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/disk.iso") {
					downloads.Add(1)
				}
				fs.ServeHTTP(w, r)
			}))
			defer srvr.Close()
			cacheDir := createTempDir(t)
			defer os.RemoveAll(cacheDir)
			dir := createTempDir(t)
			defer os.RemoveAll(dir)
			defer os.Setenv("PACKER_CACHE_DIR", os.Getenv("PACKER_CACHE_DIR"))
			os.Setenv("PACKER_CACHE_DIR", cacheDir)

			expand := strings.NewReplacer("{srvr}", srvr.URL, "{dir}", dir).Replace
			e := &compressedEnv{dir: dir}
			filesDir, targetPath := cacheDir, ""
			if tt.fields.TargetPath != "" {
				targetPath = filepath.FromSlash(expand(tt.fields.TargetPath))
				filesDir = filepath.Dir(targetPath)
			}
			var urls []string
			for _, u := range tt.fields.Url {
				urls = append(urls, expand(u))
			}

			for i, r := range tt.runs {
				if r.before != nil {
					r.before(t, e)
				}
				s := &StepDownload{
					TargetPath:  targetPath,
					Checksum:    expand(tt.fields.Checksum),
					ResultKey:   "iso_path",
					Url:         urls,
					Extension:   "iso",
					Description: tt.name,
				}
				state := testState(t)
				if got := s.Run(context.Background(), state); got != r.want {
					t.Fatalf("run %d: StepDownload.Run() = %v, want %v (error: %v)", i, got, r.want, state.Get("error"))
				}
				if r.want == multistep.ActionContinue {
					e.iso = state.Get("iso_path").(string)
					if targetPath != "" && e.iso != targetPath {
						t.Fatalf("run %d: iso_path = %s, want %s", i, e.iso, targetPath)
					}
				}
				if r.wantISO != nil {
					if diff := cmp.Diff(string(r.wantISO), string(readFile(t, e.iso))); diff != "" {
						t.Fatalf("run %d: ISO content differs: %s", i, diff)
					}
				}
				if r.wantDownloads != 0 {
					if got := int(downloads.Load()); got != r.wantDownloads {
						t.Fatalf("run %d: %d downloads, want %d", i, got, r.wantDownloads)
					}
				}
				out := state.Get("ui").(*packersdk.BasicUi).Writer.(*bytes.Buffer).String()
				if got := strings.Contains(out, "Using previously decompressed"); got != r.wantReused {
					t.Fatalf("run %d: reused decompression = %v, want %v", i, got, r.wantReused)
				}
				if diff := cmp.Diff(r.wantFiles, listCachedFiles(t, filesDir)); diff != "" {
					t.Fatalf("run %d: file list differs in %s: %s", i, filesDir, diff)
				}
				// A local source is used in place and must never be removed.
				for _, u := range urls {
					if _, err := os.Stat(u); strings.HasPrefix(u, dir) && err != nil {
						t.Fatalf("run %d: local source removed: %v", i, err)
					}
				}
			}
		})
	}
}

func TestStepDownload_findDecompressor(t *testing.T) {
	tests := []struct {
		name   string
		source string
		want   string
	}{
		{"plain iso", "https://example.com/disk.iso", ""},
		{"gz", "https://example.com/disk.iso.gz", "gz"},
		{"gz with checksum parameter", "https://example.com/disk.iso.gz?checksum=sha256:abc", "gz"},
		{"longest extension wins", "https://example.com/disk.tar.gz", "tar.gz"},
		{"tar.zst", "https://example.com/disk.iso.tar.zst", "tar.zst"},
		{"zip", "https://example.com/disk.iso.zip", "zip"},
		{"archive=false", "https://example.com/disk.iso.gz?archive=false", ""},
		{"archive=0", "https://example.com/disk.iso.gz?archive=0", ""},
		{"explicit archive parameter", "https://example.com/disk.bin?archive=xz", "xz"},
		{"forced s3 getter", "s3::https://bucket.s3.amazonaws.com/disk.iso.xz", "xz"},
		{"forced gcs getter - plain", "gcs::https://www.googleapis.com/storage/v1/bucket/disk.iso", ""},
		{"relative path", "./relative/disk.iso.bz2", "bz2"},
		{"absolute path", "/abs/disk.iso.zst", "zst"},
		{"ova", "https://example.com/disk.ova", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u, err := parseSourceURL(tt.source)
			if err != nil {
				t.Fatal(err)
			}
			got, d := findDecompressor(u)
			if d == nil {
				got = ""
			}
			if got != tt.want {
				t.Fatalf("findDecompressor(%q) = %q, want %q", tt.source, got, tt.want)
			}
		})
	}
}
