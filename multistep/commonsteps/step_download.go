// Copyright IBM Corp. 2013, 2025
// SPDX-License-Identifier: MPL-2.0

package commonsteps

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	gcs "github.com/hashicorp/go-getter/gcs/v2"
	s3 "github.com/hashicorp/go-getter/s3/v2"
	getter "github.com/hashicorp/go-getter/v2"
	urlhelper "github.com/hashicorp/go-getter/v2/helper/url"

	"github.com/hashicorp/packer-plugin-sdk/filelock"
	"github.com/hashicorp/packer-plugin-sdk/multistep"
	packersdk "github.com/hashicorp/packer-plugin-sdk/packer"
)

// StepDownload downloads a remote file using the download client within
// this package. This step handles setting up the download configuration,
// progress reporting, interrupt handling, etc.
//
// Uses:
//
//	cache packer.Cache
//	ui    packersdk.Ui
type StepDownload struct {
	// The checksum and the type of the checksum for the download
	Checksum string

	// A short description of the type of download being done. Example:
	// "ISO" or "Guest Additions"
	Description string

	// The name of the key where the final path of the ISO will be put
	// into the state.
	ResultKey string

	// The path where the result should go, otherwise it goes to the
	// cache directory.
	TargetPath string

	// A list of URLs to attempt to download this thing.
	Url []string

	// Extension is the extension to force for the file that is downloaded.
	// Some systems require a certain extension. If this isn't set, the
	// extension on the URL is used. Otherwise, this will be forced
	// on the downloaded file for every URL.
	Extension string
}

// defaultGetterReadTimeout is the read timeout for downloading operations via go-getter.
// The timeout must be long enough to accommodate large/slow downloads.
const defaultGetterReadTimeout time.Duration = 30 * time.Minute

var getterReadTimeout = defaultGetterReadTimeout
var defaultGetterClient = getter.Client{}

func init() {
	prepareGetterClient()
}

// prepareGetterClient is run in the init function but is actually extracted
// to make testing easier by providing a way to re prepare the client
func prepareGetterClient() {
	getterReadTimeout := defaultGetterReadTimeout
	if env, exists := os.LookupEnv("PACKER_GETTER_READ_TIMEOUT"); exists {
		parsedDuration, err := time.ParseDuration(env)
		if err != nil {
			panic(err)
		}
		getterReadTimeout = parsedDuration
	}
	defaultGetterClient = getter.Client{
		// Disable writing and reading through symlinks.
		DisableSymlinks: true,
		// The order of the Getters in the list may affect the result
		// depending if the Request.Src is detected as valid by multiple getters
		Getters: []getter.Getter{
			&getter.GitGetter{
				Timeout: getterReadTimeout,
				Detectors: []getter.Detector{
					new(getter.GitHubDetector),
					new(getter.GitDetector),
					new(getter.BitBucketDetector),
					new(getter.GitLabDetector),
				},
			},
			&getter.HgGetter{
				Timeout: getterReadTimeout,
			},
			new(getter.SmbClientGetter),
			new(getter.SmbMountGetter),
			&getter.HttpGetter{
				Netrc:                 true,
				XTerraformGetDisabled: true,
				HeadFirstTimeout:      getterReadTimeout,
				ReadTimeout:           getterReadTimeout,
			},
			new(getter.FileGetter),
			&gcs.Getter{
				Timeout: getterReadTimeout,
			},
			&s3.Getter{
				Timeout: getterReadTimeout,
			},
		},
	}
}

func (s *StepDownload) Run(ctx context.Context, state multistep.StateBag) multistep.StepAction {
	if len(s.Url) == 0 {
		log.Printf("No URLs were provided to Step Download. Continuing...")
		return multistep.ActionContinue
	}

	defer log.Printf("Leaving retrieve loop for %s", s.Description)

	ui := state.Get("ui").(packersdk.Ui)
	ui.Say(fmt.Sprintf("Retrieving %s", s.Description))

	var errs []error

	for _, source := range s.Url {
		if ctx.Err() != nil {
			state.Put("error", fmt.Errorf("Download canceled: %v", errs))
			return multistep.ActionHalt
		}
		ui.Say(fmt.Sprintf("Trying %s", source))
		var err error
		var dst string
		if s.Description == "OVF/OVA" && strings.HasSuffix(source, ".ovf") {
			// TODO(adrien): make go-getter allow using files in place.
			// ovf files usually point to a file in the same directory, so
			// using them in place is the only way.
			ui.Say("Using ovf inplace")
			dst = source
		} else {
			dst, err = s.download(ctx, ui, source)
		}
		if err == nil {
			state.Put(s.ResultKey, dst)
			// Track the URL you actually used for the download.
			state.Put("SourceImageURL", source)
			return multistep.ActionContinue
		}
		// may be another url will work
		errs = append(errs, err)
	}

	err := fmt.Errorf("error downloading %s: %v", s.Description, errs)
	state.Put("error", err)
	ui.Error(err.Error())
	return multistep.ActionHalt
}

func (s *StepDownload) UseSourceToFindCacheTarget(source string) (*url.URL, string, error) {
	u, err := parseSourceURL(source)
	if err != nil {
		return nil, "", fmt.Errorf("url parse: %s", err)
	}
	if checksum := u.Query().Get("checksum"); checksum != "" {
		s.Checksum = checksum
	}
	if s.Checksum != "" && s.Checksum != "none" {
		// add checksum to url query params as go getter will checksum for us
		q := u.Query()
		q.Set("checksum", s.Checksum)
		u.RawQuery = q.Encode()
	}

	// store file under sha1(hash) if set
	// hash can sometimes be a checksum url
	// otherwise, use sha1(source_url)
	var shaSum [20]byte
	if s.Checksum != "" && s.Checksum != "none" {
		shaSum = sha1.Sum([]byte(s.Checksum))
	} else {
		shaSum = sha1.Sum([]byte(u.String()))
	}
	shaSumString := hex.EncodeToString(shaSum[:])

	targetPath := s.TargetPath
	if targetPath == "" {
		targetPath = shaSumString
		if s.Extension != "" {
			targetPath += "." + s.Extension
		}
		targetPath, err = packersdk.CachePath(targetPath)
		if err != nil {
			return nil, "", fmt.Errorf("CachePath: %s", err)
		}
	} else if filepath.Ext(targetPath) == "" {
		// When an absolute path is provided
		// this adds the file to the targetPath
		if !strings.HasSuffix(targetPath, "/") {
			targetPath += "/"
		}
		targetPath += shaSumString
		if s.Extension != "" {
			targetPath += "." + s.Extension
		} else {
			targetPath += ".iso"
		}
	}
	return u, targetPath, nil
}

func (s *StepDownload) download(ctx context.Context, ui packersdk.Ui, source string) (string, error) {
	u, targetPath, err := s.UseSourceToFindCacheTarget(source)
	if err != nil {
		return "", err
	}
	lockFile := targetPath + ".lock"

	log.Printf("Acquiring lock for: %s (%s)", u.String(), lockFile)
	lock := filelock.New(lockFile)
	lock.Lock()
	defer lock.Unlock()

	wd, err := os.Getwd()
	if err != nil {
		log.Printf("get working directory: %v", err)
		// here we ignore the error in case the
		// working directory is not needed.
		// It would be better if the go-getter
		// could guess it only in cases it is
		// necessary.
	}
	// go-getter decompresses archives through a temporary directory, so its
	// "file already present with a valid checksum" check never sees the
	// cached file and compressed sources would be downloaded on every run.
	// For those sources, download the archive itself (extraction disabled)
	// to <target>.<ext> next to the target, then decompress it ourselves.
	getURL, dst := u, targetPath
	archiveType, decompressor := findDecompressor(u)
	if decompressor != nil {
		noArchive := *u
		q := noArchive.Query()
		q.Set("archive", "false")
		noArchive.RawQuery = q.Encode()
		getURL, dst = &noArchive, targetPath+"."+archiveType
		// Drop the cached archive, forcing a fresh download, when:
		//   - there is no checksum: nothing can tell the archive is current
		//     (e.g. a rolling "latest" URL), so keep the previous always-fresh
		//     behaviour;
		//   - the decompressed file is missing: deleting it has always forced
		//     a fresh download (e.g. vsphere's local_cache_overwrite).
		if _, err := os.Stat(targetPath); os.IsNotExist(err) || s.Checksum == "" || s.Checksum == "none" {
			_ = os.Remove(dst)
		}
	}
	// Whether an archive from a previous run is about to be reused, for the
	// stale-archive retry below.
	_, statErr := os.Stat(dst)
	archiveCached := decompressor != nil && statErr == nil

	ui.Say(fmt.Sprintf("Trying %s", u.String()))
	// go-getter modifies the request it is given, so each attempt needs a new one.
	newRequest := func() *getter.Request {
		return &getter.Request{
			Dst:              dst,
			Src:              getterSource(getURL),
			ProgressListener: ui,
			Pwd:              wd,
			GetMode:          getter.ModeFile,
			Inplace:          true,
		}
	}

	op, err := defaultGetterClient.Get(ctx, newRequest())
	if _, ok := err.(*getter.ChecksumError); ok && archiveCached {
		// A reused archive that fails the checksum is stale (e.g. a "latest"
		// image changed upstream). go-getter resumes into the existing file
		// instead of replacing it, so delete it and download once more.
		ui.Say(fmt.Sprintf("Cached %s does not match the checksum, downloading it again", dst))
		_ = os.Remove(dst)
		op, err = defaultGetterClient.Get(ctx, newRequest())
	}

	switch err.(type) {
	case nil: // success !
		if decompressor == nil {
			ui.Say(fmt.Sprintf("%s => %s", u.String(), op.Dst))
			return op.Dst, nil
		}
		if err := decompress(ui, decompressor, op.Dst, targetPath); err != nil {
			ui.Say(fmt.Sprintf("Decompression failed %s", err))
			// Drop a bad cached archive so the next run downloads it again.
			// op.Dst differs from dst for a local source used in place, which
			// must never be deleted.
			if op.Dst == dst {
				_ = os.Remove(dst)
			}
			return "", err
		}
		ui.Say(fmt.Sprintf("%s => %s", u.String(), targetPath))
		return targetPath, nil
	case *getter.ChecksumError:
		ui.Say(fmt.Sprintf("Checksum did not match, removing %s", dst))
		if err := os.Remove(dst); err != nil {
			ui.Error(fmt.Sprintf("Failed to remove cache file. Please remove manually: %s", dst))
		}
		return "", err
	default:
		ui.Say(fmt.Sprintf("Download failed %s", err))
		// go-getter creates the destination before requesting the source, so
		// a failed mirror would leave an empty archive behind.
		if fi, statErr := os.Stat(dst); decompressor != nil && statErr == nil && fi.Size() == 0 {
			_ = os.Remove(dst)
		}
		return "", err
	}
}

// getterSource returns the source string to hand to go-getter for u.
func getterSource(u *url.URL) string {
	src := u.String()
	if u.Scheme == "" || strings.ToLower(u.Scheme) == "file" {
		// If a local filepath, then we need to pre-process to make sure the
		// path doesn't have any multiple successive path separators; if it
		// does, go-getter will read this as a specialized go-getter-specific
		// subdirectory command, which it most likely isn't.
		src = filepath.Clean(u.String())
		// Starting with Go 1.21.0 filepath.Clean on Windows treats paths containing file: as invalid
		// so they are prefixed with a dot (.) followed by the os.PathSeparator
		if runtime.GOOS == "windows" && (src[0] == '.' && os.IsPathSeparator(src[1])) {
			src = src[2:]
		}
		if _, err := os.Stat(filepath.Clean(u.Path)); err != nil {
			// Cleaned path isn't present on system so it must be some other
			// scheme. Don't error right away; see if go-getter can figure it
			// out.
			src = u.String()
		}
	}
	return src
}

// forcedGetterRegexp matches go-getter's forced getter syntax, e.g.
// "s3::https://...".
var forcedGetterRegexp = regexp.MustCompile(`^[A-Za-z0-9]+::(.+)$`)

// findDecompressor mirrors go-getter's archive detection: an explicit
// "archive" query parameter wins, otherwise the longest known extension
// suffix of the URL path is used. The Decompressor is nil when go-getter
// would not decompress the source.
func findDecompressor(u *url.URL) (string, getter.Decompressor) {
	if v := u.Query().Get("archive"); v != "" {
		// Values like "false" map to no decompressor, as in go-getter.
		return v, getter.Decompressors[v]
	}
	path := u.Path
	// A forced getter ("s3::https://...") parses as an opaque URL with an
	// empty path, so take the path from the URL after "::".
	if m := forcedGetterRegexp.FindStringSubmatch(u.String()); m != nil {
		if inner, err := urlhelper.Parse(m[1]); err == nil {
			path = inner.Path
		}
	}
	archiveType := ""
	for k := range getter.Decompressors {
		if strings.HasSuffix(path, "."+k) && len(k) > len(archiveType) {
			archiveType = k
		}
	}
	return archiveType, getter.Decompressors[archiveType]
}

// fileStamp identifies the current version of files by their size and
// modification time.
func fileStamp(paths ...string) (string, error) {
	var b strings.Builder
	for _, p := range paths {
		fi, err := os.Stat(p)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "%d %d\n", fi.Size(), fi.ModTime().UnixNano())
	}
	return b.String(), nil
}

// decompress extracts archive into target, unless the stamp file
// (<target>.decompressed) shows target was already extracted from this exact
// archive and neither has changed since. target is replaced atomically, so it
// is never seen partially written.
func decompress(ui packersdk.Ui, d getter.Decompressor, archive, target string) error {
	stampPath := target + ".decompressed"
	if stamp, err := fileStamp(archive, target); err == nil {
		if prev, err := os.ReadFile(stampPath); err == nil && string(prev) == stamp {
			ui.Say(fmt.Sprintf("Using previously decompressed %s", target))
			return nil
		}
	}
	// The old stamp is out of date; remove it so a failed or interrupted
	// decompression leaves none behind.
	_ = os.Remove(stampPath)

	ui.Say(fmt.Sprintf("Decompressing %s => %s", archive, target))
	// Decompress next to target, then rename over it: a rename in the same
	// directory is atomic.
	tmp := target + ".decompressing"
	if err := d.Decompress(tmp, archive, false, 0); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("decompressing %s: %w", archive, err)
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	// Failing to record the stamp only costs a decompression next run.
	stamp, err := fileStamp(archive, target)
	if err == nil {
		err = os.WriteFile(stampPath, []byte(stamp), 0644)
	}
	if err != nil {
		log.Printf("not recording decompression of %s: %v", target, err)
	}
	return nil
}

func parseSourceURL(source string) (*url.URL, error) {
	if runtime.GOOS == "windows" {
		// Check that the user specified a UNC path, and promote it to an smb:// uri.
		if strings.HasPrefix(source, "\\\\") && len(source) > 2 && source[2] != '?' {
			source = filepath.ToSlash(source[2:])
			source = fmt.Sprintf("smb://%s", source)
		}
	}

	u, err := urlhelper.Parse(source)
	return u, err
}

func (s *StepDownload) Cleanup(multistep.StateBag) {}
