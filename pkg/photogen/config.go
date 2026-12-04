package photogen

import (
	"fmt"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

var validSiteID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// HeroConfig holds the resolved hero image parameters for site-level hero generation.
type HeroConfig struct {
	ImagePath string // absolute path to the source image
	Crop      string // vertical crop anchor: "top" | "center" | "bottom"
}

// Config captures build parameters for the photogen pipeline.
type Config struct {
	// OutputRoot is the destination directory for generated assets and JSON.
	OutputRoot string
	// SiteID is the site identifier from settings.id; all output goes under albums/{SiteID}/.
	SiteID string
	// DryRun toggles side effect free execution for smoke-testing.
	DryRun bool
	// Limit caps the number of photos processed per album (0 = no limit).
	Limit int
	// Force regenerates output files even if they already exist.
	Force bool
	// Resize enables generating resized image variants (thumb, grid, full).
	Resize bool
	// Index enables generating JSON index files (albums.json and per-album index.json).
	Index bool
	// SiteName is the site title displayed in the browser and OG tags.
	SiteName string
	// SiteURL is the base URL for sitemap and OG tag generation (e.g., "https://photos.example.com").
	SiteURL string
	// SiteDescription is the meta description and OG description for the home page.
	SiteDescription string
	// CopyrightOwner is the name shown in the footer copyright line.
	CopyrightOwner string
	// CopyrightYear is the start year shown in the footer copyright line.
	CopyrightYear int
	// AllowCrawling controls robots.txt: true = allow all; false = disallow all.
	AllowCrawling bool
	// NumWorkers is the number of concurrent resize workers (0 = auto-detect based on CPU count).
	NumWorkers int
	// MaxVideoMB caps each transcoded video at this many MiB, downscaling and lowering the
	// bitrate of any clip over it (-max-video-mb). 0 means no cap.
	MaxVideoMB int
	// Warn collects warnings for re-display at the end of the run.
	Warn *WarnCollector
	// Encrypt holds encryption configuration. nil means no encryption.
	Encrypt *EncryptConfig
	// Clean removes stale output files after processing.
	Clean bool
	// Hero holds the hero image config. nil means no hero.
	Hero *HeroConfig
	// CustomCSS is the absolute path to a CSS file to copy to the output. Empty means none.
	CustomCSS string
	// DefaultTheme is the site's default color theme: "light" or "dark". Empty means "dark".
	DefaultTheme string
	// SiteTitleHTML is HTML for the site title displayed on the home page. Falls back to SiteName.
	SiteTitleHTML string
	// SiteSubtitleHTML is HTML shown below the site title on the home page.
	SiteSubtitleHTML string
	// SiteOverviewHTML is HTML shown above the album cards on the home page.
	SiteOverviewHTML string
	// AlbumNav replaces the default "← Albums" link in the album page header. Empty means
	// the default link is used.
	AlbumNav []NavLink
	// MetaCache caches photo metadata between runs so unchanged photos are not
	// re-decoded. nil disables caching.
	MetaCache *MetaCache
	// Sync describes the sync stage for the run summary. nil means no album syncs.
	Sync *SyncSummary
	// expectedFiles tracks files generated in this run (for --clean).
	expectedFiles map[string]bool
}

// SyncSummary is what the run summary says about syncing. It exists only for reporting:
// the sync stage itself reads everything it needs off the individual AlbumConfigs.
type SyncSummary struct {
	// Root is the resolved sync directory.
	Root string
	// Albums is how many albums have a sync: block.
	Albums int
	// Skip records that -no-sync was given.
	Skip bool
}

// AlbumConfig describes an album source folder and metadata overrides.
type AlbumConfig struct {
	// Slug is used in filenames and such
	Slug string
	// Name is a human-readable label surfaced in logs.
	Name string
	// Path is the absolute or repo-relative directory containing original photos.
	Path string
	// Cover is the source-relative path of the cover photo (e.g. "subfolder/photo.jpg"),
	// optional — defaults to the first photo.
	Cover string
	// ManualSortOrder, if true, uses the order from photogen.txt (if present)
	// instead of sorting photos by EXIF date.
	ManualSortOrder bool
	// Recurse, if true, collects photos from subdirectories recursively.
	// Subdirectory photos get a prefixed ID to avoid name collisions.
	Recurse bool
	// Description is an optional blurb shown on the album page.
	Description string
	// LongDescriptionHTML is optional HTML shown on the album page between the header and
	// the photo grid. It rides in the album index, so it is encrypted with the album.
	LongDescriptionHTML string
	// Sync, when set, means Path is a folder the sync stage owns and fills from an
	// upstream provider rather than a folder the user maintains. Nil for a local album.
	Sync *AlbumSyncConfig
}

// AlbumSyncConfig is the resolved, run-ready form of an album's sync: block.
type AlbumSyncConfig struct {
	// Provider is the registered provider name ("immich", "photoprism", "mock").
	Provider string
	// AlbumID identifies the album upstream.
	AlbumID string
	// Captions is whether photogen.txt is written and maintained from the upstream
	// descriptions. The YAML default is true.
	Captions bool
	// Mock holds the mock provider's resolved settings. Nil for every other provider.
	Mock *MockSyncConfig
	// Immich holds the immich provider's resolved settings. Nil for every other provider.
	Immich *ImmichSyncConfig
	// PhotoPrism holds the photoprism provider's resolved settings. Nil for every other
	// provider.
	PhotoPrism *PhotoPrismSyncConfig
}

// ImmichSyncConfig is the resolved form of an album whose provider is immich. There is no
// immich: block in the YAML — Immich needs no per-album settings — so this exists only to
// hand the provider the path its credentials live at, which is the one thing it cannot work
// out for itself.
type ImmichSyncConfig struct {
	// EnvFile is <config-dir>/immich.env. A missing file is not an error: the real
	// environment may supply everything, which is what CI and Docker runs do.
	EnvFile string
}

// PhotoPrismSyncConfig is the resolved form of an album whose provider is photoprism. Like
// ImmichSyncConfig, it exists only to hand the provider the path its credentials live at.
type PhotoPrismSyncConfig struct {
	// EnvFile is <config-dir>/photoprism.env. A missing file is not an error: the real
	// environment may supply everything.
	EnvFile string
}

// MockSyncConfig is the resolved form of a sync.mock: block, with its paths made absolute.
type MockSyncConfig struct {
	// AssetsPath is the listing fixture.
	AssetsPath string
	// MediaDir is the folder Fetch reads bytes from.
	MediaDir string
	// Fail is "", "list" or "fetch".
	Fail string
}

// ValidateSiteID checks a resolved site ID (settings.id, or -site-id). It is separate from
// Validate because the ID names directories before the rest of the config is checked:
// CreateSyncDirs runs first, and an empty ID or one containing .. would put folders in the
// wrong place.
func ValidateSiteID(id string) error {
	if id == "" {
		return fmt.Errorf("settings.id is required")
	}
	if !validSiteID.MatchString(id) {
		return fmt.Errorf("settings.id %q must contain only lowercase letters, digits, and hyphens", id)
	}
	if len(id) > slugMaxLen {
		return fmt.Errorf("settings.id %q must be at most %d characters", id, slugMaxLen)
	}
	return nil
}

// Validate ensures the config is valid before running processors.
func (c *Config) Validate() error {
	if c.OutputRoot == "" {
		return fmt.Errorf("output directory must be set")
	}
	if err := ValidateSiteID(c.SiteID); err != nil {
		return err
	}
	if c.SiteName == "" {
		return fmt.Errorf("settings.site_name is required")
	}
	if c.SiteDescription == "" {
		return fmt.Errorf("settings.site_description is required")
	}
	if c.CopyrightOwner == "" {
		return fmt.Errorf("settings.copyright_owner is required")
	}
	if c.CopyrightYear == 0 {
		return fmt.Errorf("settings.copyright_year is required")
	}
	if c.Encrypt != nil {
		if err := c.Encrypt.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// SiteOutputPath returns the root output directory for all photogen-generated content:
// {OutputRoot}/{SiteID}[/parts...]
// OutputRoot is the albums directory (e.g. "albums" or an absolute path), set from
// DDPHOTOS_ALBUMS_DIR. The SiteID subdirectory is appended automatically.
func (c *Config) SiteOutputPath(parts ...string) string {
	base := []string{c.OutputRoot, c.SiteID}
	return filepath.Join(append(base, parts...)...)
}

// PhotoWebPName returns the WebP output filename for a photo in the given album.
// UUID-format names are only used when the album has an effective password;
// public albums always use the original WebP filename.
func (c *Config) PhotoWebPName(slug, filename string) string {
	return c.PhotoOutputName(slug, filename, ".webp")
}

// PhotoOutputName returns the output filename for a derived artifact of a source file,
// with the given extension. A video uses it once for the .mp4 and once per image size
// (via PhotoWebPName) for the poster stills. Every call is derived from the original
// source filename, so an encrypted album's MP4 and posters share an unguessable stem.
func (c *Config) PhotoOutputName(slug, filename, outExt string) string {
	if c.IsAlbumEncrypted(slug) {
		return c.Encrypt.PhotoOutputName(filename, outExt)
	}
	ext := filepath.Ext(filename)
	return filename[:len(filename)-len(ext)] + outExt
}

// IsSiteEncrypted reports whether the site-wide password is configured.
func (c *Config) IsSiteEncrypted() bool {
	return c.Encrypt != nil && c.Encrypt.IsSiteEncrypted()
}

// IsAlbumEncrypted reports whether the given album has a password.
func (c *Config) IsAlbumEncrypted(slug string) bool {
	return c.Encrypt != nil && c.Encrypt.IsAlbumEncrypted(slug)
}

// HasPerAlbumPassword reports whether the album has its own dedicated password.
func (c *Config) HasPerAlbumPassword(slug string) bool {
	return c.Encrypt != nil && c.Encrypt.HasPerAlbumPassword(slug)
}

// HasAnyPassword reports whether any password is configured, site-wide or per-album.
func (c *Config) HasAnyPassword() bool {
	return c.Encrypt != nil && c.Encrypt.HasAnyPassword()
}

// JsonNames returns the output filename and its counterpart for a JSON artifact.
// When the site is encrypted, the primary file gets the ".enc.json" suffix.
func (c *Config) JsonNames(base string) (output, counterpart string) {
	return jsonNames(base, c.IsSiteEncrypted())
}

// TrackFile registers path as a file generated in this run (for --clean).
// No-op if InitClean has not been called.
func (c *Config) TrackFile(path string) {
	if c.expectedFiles != nil {
		c.expectedFiles[path] = true
	}
}

// InitClean enables expected-file tracking for --clean.
// Must be called before processing begins.
func (c *Config) InitClean() {
	c.expectedFiles = map[string]bool{}
}

// ExpectedFiles returns the set of files tracked via TrackFile.
func (c *Config) ExpectedFiles() map[string]bool {
	return c.expectedFiles
}

// Summary returns a multi-line human-readable summary of the Config fields that
// are not already reported in the caller's info line (mode, limit, site ID).
func (c *Config) Summary() string {
	on := func(b bool) string {
		if b {
			return "yes"
		}
		return "no"
	}

	encryptDesc := "none"
	if c.Encrypt != nil {
		var parts []string
		if c.Encrypt.IsSiteEncrypted() {
			parts = append(parts, "site")
		}
		if n := len(c.Encrypt.AlbumPasswords); n > 0 {
			parts = append(parts, fmt.Sprintf("%d album(s)", n))
		}
		if len(parts) == 0 {
			parts = append(parts, "key only")
		}
		encryptDesc = strings.Join(parts, " + ")
		if c.Encrypt.PwFile != "" {
			encryptDesc += fmt.Sprintf(" (%s)", c.Encrypt.PwFile)
		}
	}

	heroDesc := "none"
	if c.Hero != nil {
		crop := c.Hero.Crop
		if crop == "" {
			crop = "center"
		}
		heroDesc = fmt.Sprintf("yes (%s)", crop)
	}

	cssDesc := "none"
	if c.CustomCSS != "" {
		cssDesc = c.CustomCSS
	}

	syncDesc := "none"
	if c.Sync != nil {
		syncDesc = fmt.Sprintf("%s (%d album(s))", c.Sync.Root, c.Sync.Albums)
		if c.Sync.Skip {
			syncDesc += " [skipped: -no-sync]"
		}
	}

	cacheDesc := "disabled"
	if c.MetaCache != nil {
		cacheDesc = fmt.Sprintf("%s (%d entries)", c.MetaCache.path, c.MetaCache.Len())
		if c.Force {
			cacheDesc += " [rebuilding: -force]"
		}
	}

	videoDesc := "no size cap"
	if c.MaxVideoMB > 0 {
		videoDesc = fmt.Sprintf("capped at %d MB", c.MaxVideoMB)
	}

	lines := []string{
		fmt.Sprintf("  output:   %s", c.SiteOutputPath()),
		fmt.Sprintf("  resize:   %s", on(c.Resize)),
		fmt.Sprintf("  index:    %s", on(c.Index)),
		fmt.Sprintf("  force:    %s", on(c.Force)),
		fmt.Sprintf("  clean:    %s", on(c.Clean)),
		fmt.Sprintf("  workers:  %d", c.Workers()),
		fmt.Sprintf("  video:    %s", videoDesc),
		fmt.Sprintf("  cache:    %s", cacheDesc),
		fmt.Sprintf("  site_url: %s", c.SiteURL),
		fmt.Sprintf("  encrypt:  %s", encryptDesc),
		fmt.Sprintf("  hero:     %s", heroDesc),
		fmt.Sprintf("  css:      %s", cssDesc),
		fmt.Sprintf("  sync:     %s", syncDesc),
	}
	return strings.Join(lines, "\n")
}

// Workers returns the number of concurrent resize workers to use. If NumWorkers
// is positive it is used as-is; otherwise it auto-detects as NumCPU/2, min 2.
func (c *Config) Workers() int {
	if c.NumWorkers > 0 {
		return c.NumWorkers
	}
	n := runtime.NumCPU() / 2
	if n < 2 {
		return 2
	}
	return n
}
