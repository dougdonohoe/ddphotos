package photogen

import (
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// requireVideoTools skips the test when ffmpeg is unavailable, so `make test` still passes
// on a machine that has never needed video. CI installs ffmpeg so these actually run.
func requireVideoTools(t *testing.T) {
	t.Helper()
	if _, err := ensureVideoTools(); err != nil {
		t.Skipf("skipping: %v", err)
	}
}

func TestIsMediaFile(t *testing.T) {
	tests := []struct {
		name         string
		photo, video bool
	}{
		{"IMG_1234.jpg", true, false},
		{"IMG_1234.JPG", true, false},
		{"photo.heic", true, false},
		{"photo.avif", true, false},
		{"photo.webp", true, false},
		{"photo.png", true, false},
		{"photo.tif", true, false},
		{"photo.tiff", true, false},
		{"clip.mov", false, true},
		{"clip.MOV", false, true},
		{"clip.mp4", false, true},
		{"clip.m4v", false, true},
		{"notes.txt", false, false},
		{"photogen.txt", false, false},
		{"Ski 2007", false, false},
		{"no-extension", false, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.photo, IsPhotoFile(tc.name), "IsPhotoFile")
			assert.Equal(t, tc.video, IsVideoFile(tc.name), "IsVideoFile")
			assert.Equal(t, tc.photo || tc.video, IsMediaFile(tc.name), "IsMediaFile")
		})
	}
}

// TestHeroRejectsVideo pins the deliberate asymmetry: the scan accepts video, but a hero
// image does not. A hero is a hard-cropped still produced by libvips, which cannot open a
// video container at all.
func TestHeroRejectsVideo(t *testing.T) {
	af := &AlbumsFile{
		Settings: AlbumsSettings{
			ID: "test", SiteName: "n", SiteDescription: "d",
			CopyrightOwner: "o", CopyrightYear: 2026,
			Hero: &HeroEntry{Image: "clip.mov"},
		},
		Albums: []AlbumEntry{{Slug: "a", Name: "A", Source: "/tmp"}},
	}
	err := af.validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported extension")
	assert.True(t, IsMediaFile("clip.mov"), "sanity: the scan does accept this file")
}

func TestReadVideoMetadata(t *testing.T) {
	requireVideoTools(t)

	tests := []struct {
		name       string
		filename   string
		wantWidth  int
		wantHeight int
		wantOrient string
		wantDate   string // empty means zero time expected
	}{
		{
			name:       "landscape hevc with creation time",
			filename:   "landscape.mov",
			wantWidth:  320,
			wantHeight: 240,
			wantOrient: "landscape",
			wantDate:   "2019-12-29",
		},
		{
			// The whole point of this fixture: ffprobe reports the stored 320x240, but a
			// 90-degree display matrix means it is really shown as 240x320. Reporting the
			// raw numbers lays the clip out as a landscape box in the justified grid.
			name:       "rotated portrait reports display dimensions",
			filename:   "portrait-rotated.mov",
			wantWidth:  240,
			wantHeight: 320,
			wantOrient: "portrait",
			wantDate:   "",
		},
		{
			name:       "no creation time yields zero date",
			filename:   "no-date.mp4",
			wantWidth:  320,
			wantHeight: 240,
			wantOrient: "landscape",
			wantDate:   "",
		},
		{
			name:       "silent video still reads",
			filename:   "silent.mp4",
			wantWidth:  320,
			wantHeight: 240,
			wantOrient: "landscape",
			wantDate:   "2020-06-15",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			meta, err := ReadVideoMetadata(filepath.Join("testdata", tc.filename))
			require.NoError(t, err)

			assert.Equal(t, tc.wantWidth, meta.Width)
			assert.Equal(t, tc.wantHeight, meta.Height)
			assert.Equal(t, tc.wantOrient, meta.Orientation)
			assert.Greater(t, meta.Duration, 0.0, "duration should be populated")

			if tc.wantDate == "" {
				assert.True(t, meta.DateTaken.IsZero(), "expected zero date, got %s", meta.DateTaken)
			} else {
				require.False(t, meta.DateTaken.IsZero(), "expected a date")
				assert.Equal(t, tc.wantDate, meta.DateTaken.Format("2006-01-02"))
			}
		})
	}
}

// TestReadMediaMetadataDispatch confirms a video never reaches libvips, which would
// otherwise fail with an opaque load error.
func TestReadMediaMetadataDispatch(t *testing.T) {
	requireVideoTools(t)

	video, err := ReadMediaMetadata(filepath.Join("testdata", "landscape.mov"))
	require.NoError(t, err)
	assert.Equal(t, 320, video.Width)
	assert.Greater(t, video.Duration, 0.0)

	photo, err := ReadMediaMetadata(filepath.Join("testdata", "no-exif.jpg"))
	require.NoError(t, err)
	assert.Zero(t, photo.Duration, "stills carry no duration")
}

func TestTranscodeVideo(t *testing.T) {
	requireVideoTools(t)

	t.Run("produces a playable H.264 mp4", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "out.mp4")
		res, err := TranscodeVideo(filepath.Join("testdata", "landscape.mov"), out, TranscodeOptions{}, false, false)
		require.NoError(t, err)
		assert.True(t, res.Written)

		meta, err := ReadVideoMetadata(out)
		require.NoError(t, err)
		assert.Equal(t, 320, meta.Width)
		assert.Equal(t, 240, meta.Height)
	})

	t.Run("rotated source transcodes upright", func(t *testing.T) {
		// The scale filter sees the frame after the display matrix is applied, so this
		// comes out portrait with no rotation handling in our code. Pinned because a
		// well-meaning "fix" that rotates explicitly would double-rotate it.
		out := filepath.Join(t.TempDir(), "out.mp4")
		_, err := TranscodeVideo(filepath.Join("testdata", "portrait-rotated.mov"), out, TranscodeOptions{}, false, false)
		require.NoError(t, err)

		meta, err := ReadVideoMetadata(out)
		require.NoError(t, err)
		assert.Equal(t, 240, meta.Width, "should be portrait")
		assert.Equal(t, 320, meta.Height)
		assert.Equal(t, "portrait", meta.Orientation)
	})

	t.Run("silent source does not fail the optional audio mapping", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "out.mp4")
		_, err := TranscodeVideo(filepath.Join("testdata", "silent.mp4"), out, TranscodeOptions{}, false, false)
		require.NoError(t, err)
		assert.FileExists(t, out)
	})

	t.Run("downscales to the long-edge maximum", func(t *testing.T) {
		// The fixtures are deliberately tiny, so build a big one to prove the cap works
		// and that the aspect ratio survives it.
		src := filepath.Join(t.TempDir(), "big.mp4")
		tools, err := ensureVideoTools()
		require.NoError(t, err)
		require.NoError(t, runCommand(tools.ffmpeg, "-v", "error", "-y",
			"-f", "lavfi", "-i", "testsrc2=size=1920x1080:rate=10:duration=1",
			"-c:v", "libx264", "-preset", "ultrafast", src))

		out := filepath.Join(t.TempDir(), "out.mp4")
		_, err = TranscodeVideo(src, out, TranscodeOptions{}, false, false)
		require.NoError(t, err)

		meta, err := ReadVideoMetadata(out)
		require.NoError(t, err)
		assert.Equal(t, videoMaxDimension, meta.Width)
		assert.Equal(t, 720, meta.Height)
	})

	t.Run("skips an existing output unless forced", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "out.mp4")
		_, err := TranscodeVideo(filepath.Join("testdata", "landscape.mov"), out, TranscodeOptions{}, false, false)
		require.NoError(t, err)

		res, err := TranscodeVideo(filepath.Join("testdata", "landscape.mov"), out, TranscodeOptions{}, false, false)
		require.NoError(t, err)
		assert.True(t, res.Skipped, "second run should skip")

		res, err = TranscodeVideo(filepath.Join("testdata", "landscape.mov"), out, TranscodeOptions{}, true, false)
		require.NoError(t, err)
		assert.True(t, res.Written, "force should rewrite")
	})

	t.Run("dry run writes nothing", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "out.mp4")
		res, err := TranscodeVideo(filepath.Join("testdata", "landscape.mov"), out, TranscodeOptions{}, false, true)
		require.NoError(t, err)
		assert.True(t, res.DryRun)
		assert.NoFileExists(t, out)
	})

	t.Run("leaves no temp file behind on failure", func(t *testing.T) {
		dir := t.TempDir()
		out := filepath.Join(dir, "out.mp4")
		_, err := TranscodeVideo(filepath.Join("testdata", "does-not-exist.mov"), out, TranscodeOptions{}, false, false)
		require.Error(t, err)

		entries, readErr := os.ReadDir(dir)
		require.NoError(t, readErr)
		assert.Empty(t, entries, "a failed transcode must not leave a partial .tmp.mp4 that the next run would accept")
	})
}

func TestExtractPoster(t *testing.T) {
	requireVideoTools(t)

	t.Run("poster from a rotated source is already upright", func(t *testing.T) {
		// ffmpeg applies the display matrix on decode, so no rotation belongs in
		// ExtractPoster. Pinned so nobody adds one.
		out := filepath.Join(t.TempDir(), "poster.jpg")
		require.NoError(t, ExtractPoster(filepath.Join("testdata", "portrait-rotated.mov"), out, 0.5))

		meta, err := ReadPhotoMetadata(out)
		require.NoError(t, err)
		assert.Equal(t, 240, meta.Width)
		assert.Equal(t, 320, meta.Height)
		assert.Equal(t, "portrait", meta.Orientation)
	})

	t.Run("poster is a real decodable image", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "poster.jpg")
		require.NoError(t, ExtractPoster(filepath.Join("testdata", "landscape.mov"), out, 0.5))

		meta, err := ReadPhotoMetadata(out)
		require.NoError(t, err)
		assert.Equal(t, 320, meta.Width)
		assert.Equal(t, 240, meta.Height)
	})
}

func TestPosterOffset(t *testing.T) {
	tests := []struct {
		name     string
		duration float64
		want     float64
	}{
		{"long clip uses the one second default", 30, 1.0},
		{"exactly two seconds uses the default", 2, 1.0},
		{"short clip uses its midpoint", 1.0, 0.5},
		{"very short clip stays inside the clip", 0.4, 0.2},
		{"unknown duration falls back to the first frame", 0, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := PosterOffset(tc.duration, nil)
			assert.Equal(t, tc.want, got)
			if tc.duration > 0 {
				assert.Less(t, got, tc.duration, "offset must land inside the clip")
			}
		})
	}
}

func TestPosterOffset_Requested(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	tests := []struct {
		name      string
		duration  float64
		requested float64
		want      float64
	}{
		{"inside the clip is used as is", 30, 2.1, 2.1},
		{"zero is the first frame", 30, 0, 0},
		{"overrides the short-clip midpoint", 1.0, 0.2, 0.2},
		{"negative is clamped to zero", 30, -3, 0},
		{"past the end is capped before it", 10, 99, 10 - posterEndMargin},
		{"exactly the end is capped before it", 10, 10, 10 - posterEndMargin},
		{"a clip shorter than the margin uses its first frame", 0.05, 1, 0},
		{"unknown duration keeps the lower bound only", 0, 2.5, 2.5},
		{"NaN is treated as unset", 30, math.NaN(), posterMaxOffset},
		{"+Inf is capped", 10, math.Inf(1), 10 - posterEndMargin},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.InDelta(t, tc.want, PosterOffset(tc.duration, f(tc.requested)), 1e-9)
		})
	}
}

func TestIsQuarterTurn(t *testing.T) {
	// Phone video commonly reports -90; upside-down footage reports 180, which does not
	// swap the axes.
	for _, deg := range []float64{90, -90, 270, -270, 450} {
		assert.True(t, isQuarterTurn(deg), "%v should swap width and height", deg)
	}
	for _, deg := range []float64{0, 180, -180, 360} {
		assert.False(t, isQuarterTurn(deg), "%v should not swap width and height", deg)
	}
}

func TestParseVideoCreationTime(t *testing.T) {
	t.Run("rfc3339 with fractional seconds", func(t *testing.T) {
		got := parseVideoCreationTime("2019-12-29T23:27:41.000000Z")
		assert.Equal(t, "2019-12-29 23:27:41", got.Format("2006-01-02 15:04:05"))
	})
	t.Run("offset is normalized to utc", func(t *testing.T) {
		got := parseVideoCreationTime("2019-12-29T18:27:41-05:00")
		assert.Equal(t, "2019-12-29 23:27:41", got.Format("2006-01-02 15:04:05"))
		assert.Equal(t, "UTC", got.Location().String())
	})
	for _, s := range []string{"", "not a date", "0000-00-00T00:00:00Z"} {
		t.Run("unparseable: "+s, func(t *testing.T) {
			assert.True(t, parseVideoCreationTime(s).IsZero())
		})
	}
}

func TestParseAppleCreationDate(t *testing.T) {
	// ocean.mov in the sample site: shot at 10:02 in Spain, creation_time 08:02Z.
	t.Run("keeps wall-clock time and drops the offset", func(t *testing.T) {
		got := parseAppleCreationDate("2024-05-14T10:02:02+0200")
		assert.Equal(t, "2024-05-14 10:02:02", got.Format("2006-01-02 15:04:05"))
		assert.Equal(t, "UTC", got.Location().String())
	})
	t.Run("colon offset", func(t *testing.T) {
		got := parseAppleCreationDate("2024-05-14T10:02:02-07:00")
		assert.Equal(t, "2024-05-14 10:02:02", got.Format("2006-01-02 15:04:05"))
	})
	for _, s := range []string{"", "not a date", "2024-05-14 10:02:02"} {
		t.Run("unparseable: "+s, func(t *testing.T) {
			assert.True(t, parseAppleCreationDate(s).IsZero())
		})
	}
}

func TestVideoDateTaken(t *testing.T) {
	t.Run("apple creationdate wins over creation_time", func(t *testing.T) {
		got := videoDateTaken("2024-05-14T10:02:02+0200", "2024-05-14T08:02:02.000000Z")
		assert.Equal(t, "2024-05-14 10:02:02", got.Format("2006-01-02 15:04:05"))
	})
	t.Run("falls back to creation_time", func(t *testing.T) {
		got := videoDateTaken("", "2024-05-14T08:02:02.000000Z")
		assert.Equal(t, "2024-05-14 08:02:02", got.Format("2006-01-02 15:04:05"))
	})
	t.Run("unparseable apple date falls back", func(t *testing.T) {
		got := videoDateTaken("garbage", "2024-05-14T08:02:02.000000Z")
		assert.Equal(t, "2024-05-14 08:02:02", got.Format("2006-01-02 15:04:05"))
	})
	t.Run("neither yields zero", func(t *testing.T) {
		assert.True(t, videoDateTaken("", "").IsZero())
	})
}

// TestReadVideoMetadataAppleCreationDate reads an iPhone-style clip end to end: ffprobe must
// surface the QuickTime tag, and its local time must win over the UTC creation_time, or the
// clip sorts hours away from the photos shot beside it.
func TestReadVideoMetadataAppleCreationDate(t *testing.T) {
	requireVideoTools(t)
	tools, err := ensureVideoTools()
	require.NoError(t, err)

	src := filepath.Join(t.TempDir(), "iphone.mov")
	require.NoError(t, runCommand(tools.ffmpeg, "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=64x48:rate=5:duration=0.4",
		"-c:v", "libx264", "-preset", "ultrafast",
		"-metadata", "com.apple.quicktime.creationdate=2024-05-14T10:02:02+0200",
		"-movflags", "use_metadata_tags", src))

	meta, err := ReadVideoMetadata(src)
	require.NoError(t, err)
	assert.Equal(t, "2024-05-14 10:02:02", meta.DateTaken.Format("2006-01-02 15:04:05"))
}

func TestVideoOutputNaming(t *testing.T) {
	// The unencrypted path swaps the extension whatever the source case. This is the call
	// ResizePhotos actually makes; a video has no naming helper of its own.
	c := &Config{}
	assert.Equal(t, "clip.mp4", c.PhotoOutputName("a", "clip.mov", ".mp4"))
	assert.Equal(t, "clip.mp4", c.PhotoOutputName("a", "clip.MOV", ".mp4"))
	assert.Equal(t, "clip.mp4", c.PhotoOutputName("a", "clip.mp4", ".mp4"))

	t.Run("encrypted albums share one stem across outputs", func(t *testing.T) {
		// The MP4 and its poster must hash to the same unguessable stem, or the pair is
		// trivially correlated by anyone who can list the directory.
		ec := &EncryptConfig{HMACKey: "test-key"}
		video := ec.PhotoOutputName("clip.mov", ".mp4")
		poster := ec.PhotoOutputName("clip.mov", ".webp")

		assert.Equal(t, ".mp4", filepath.Ext(video))
		assert.Equal(t, ".webp", filepath.Ext(poster))
		assert.NotContains(t, video, "clip")
		assert.Equal(t,
			video[:len(video)-len(".mp4")],
			poster[:len(poster)-len(".webp")],
			"video and poster must share a stem")
	})

	t.Run("unencrypted albums keep the original name", func(t *testing.T) {
		ec := &EncryptConfig{}
		assert.Equal(t, "clip.mp4", ec.PhotoOutputName("clip.mov", ".mp4"))
		assert.Equal(t, "clip.webp", ec.PhotoOutputName("clip.mov", ".webp"))
	})
}

// TestCoverImageSource covers a bug found in end-to-end testing: an album whose first (or
// configured) item is a video fed the .mov straight into libvips, failing the entire run
// with "unsupported image format". The cover must come from the generated poster instead.
func TestCoverImageSource(t *testing.T) {
	ap := &AlbumProcessor{
		Config:      &Config{OutputRoot: "/out", SiteID: "site"},
		AlbumConfig: &AlbumConfig{Slug: "trip"},
	}

	still := &Photo{FileName: "photo.jpg", AbsolutePath: "/src/photo.jpg"}
	assert.Equal(t, "/src/photo.jpg", ap.coverImageSource(still),
		"a still is read from its original source")

	video := &Photo{FileName: "clip.mov", AbsolutePath: "/src/clip.mov", IsVideo: true}
	got := ap.coverImageSource(video)
	assert.Equal(t, filepath.Join("/out", "site", "trip", "full", "clip.webp"), got)
	assert.NotContains(t, got, ".mov", "libvips can never be handed the video container")
}

// TestReadMetadataWithoutConfig pins the uncached branch of readMetadata. An
// AlbumProcessor built without a Config (as several unit tests do) bypasses the metadata
// cache and reads the file directly, and that branch has to dispatch on media kind just
// like the cached one — libvips cannot open a video container, so a .mov sent to
// ReadPhotoMetadata fails with "unsupported image format".
func TestReadMetadataWithoutConfig(t *testing.T) {
	requireVideoTools(t)

	ap := &AlbumProcessor{AlbumConfig: &AlbumConfig{Slug: "trip"}}
	require.Nil(t, ap.Config, "the point of this test is the nil-Config path")

	meta, err := ap.readMetadata(filepath.Join("testdata", "landscape.mov"))
	require.NoError(t, err)
	assert.Positive(t, meta.Width)
	assert.Positive(t, meta.Height)
	assert.Positive(t, meta.Duration, "video metadata carries a duration")
}

func TestVideoOversizeWarning(t *testing.T) {
	dir := t.TempDir()

	small := filepath.Join(dir, "small.mp4")
	require.NoError(t, os.WriteFile(small, make([]byte, 1024), 0o644))
	assert.Empty(t, VideoOversizeWarning(small))

	big := filepath.Join(dir, "big.mp4")
	require.NoError(t, os.WriteFile(big, make([]byte, videoSizeWarnBytes+1), 0o644))
	warn := VideoOversizeWarning(big)
	assert.Contains(t, warn, "big.mp4")
	assert.Contains(t, warn, "Cloudflare")
	assert.Contains(t, warn, "-max-video-mb 25", "with no cap, the warning names the fix")

	assert.Empty(t, VideoOversizeWarning(filepath.Join(dir, "missing.mp4")))

}

func TestPlanCappedEncode(t *testing.T) {
	const mib = 1024 * 1024
	tests := []struct {
		name     string
		maxBytes int64
		duration float64
		wantDim  int
		wantOK   bool
	}{
		// 25 MiB over a 30s clip leaves ~6.4 Mbps: no downscale needed.
		{"short clip keeps full size", 25 * mib, 30, videoMaxDimension, true},
		// ~2.1 Mbps: still above the top rung's floor.
		{"90 seconds keeps full size", 25 * mib, 89, videoMaxDimension, true},
		// ~1.1 Mbps.
		{"three minutes steps down once", 25 * mib, 180, 960, true},
		// 5:55, the length of a real clip that came out at 66 MB: ~440 kbps of video.
		{"six minutes steps down twice", 25 * mib, 355, 720, true},
		// ~200 kbps.
		{"ten minutes takes the last rung", 25 * mib, 600, 480, true},
		// ~45 kbps of video once audio is paid for: nothing is watchable.
		{"an hour cannot fit", 25 * mib, 3600, 0, false},
		{"unknown duration cannot be planned", 25 * mib, 0, 0, false},
		{"no cap is no plan", 0, 30, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan, ok := planCappedEncode(tt.maxBytes, tt.duration)
			require.Equal(t, tt.wantOK, ok)
			if !ok {
				return
			}
			assert.Equal(t, tt.wantDim, plan.maxDimension)
			// The guarantee the plan exists for: a VBV-bounded stream plus audio, worst
			// case, still fits.
			worstBytes := float64(plan.maxrateKbps+videoAudioKbps) * 1000 / 8 * (tt.duration + 1)
			assert.LessOrEqual(t, worstBytes, float64(tt.maxBytes))
		})
	}
}

func TestVideoCapVariant(t *testing.T) {
	assert.Empty(t, VideoCapVariant(0), "no cap is the default variant")
	assert.Equal(t, "max-video-mb=25", VideoCapVariant(25))
	assert.NotEqual(t, VideoCapVariant(20), VideoCapVariant(25), "changing the cap must redo capped clips")
}

// makeNoisyClip writes a clip that a CRF encode cannot shrink: full-frame noise changes
// every pixel every frame, so 6 seconds of it comes out at several MB, over a 1 MB cap.
func makeNoisyClip(t *testing.T) (path string, duration float64) {
	t.Helper()
	tools, err := ensureVideoTools()
	require.NoError(t, err)
	path = filepath.Join(t.TempDir(), "noisy.mp4")
	require.NoError(t, runCommand(tools.ffmpeg, "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=10:duration=6,noise=alls=80:allf=t",
		"-c:v", "libx264", "-preset", "ultrafast", "-crf", "18", path))
	meta, err := ReadVideoMetadata(path)
	require.NoError(t, err)
	return path, meta.Duration
}

// assertNothingWritten checks that a failed transcode left nothing at out, temp file included,
// so the next run does not take a half-made or oversized MP4 as done.
func assertNothingWritten(t *testing.T, out string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Dir(out))
	require.NoError(t, err)
	assert.Empty(t, entries, "a failed transcode must leave nothing behind")
}

func TestTranscodeVideo_MaxMB(t *testing.T) {
	requireVideoTools(t)
	src, duration := makeNoisyClip(t)

	t.Run("a clip over the cap is downscaled to fit", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "out.mp4")
		res, err := TranscodeVideo(src, out, TranscodeOptions{MaxMB: 1, Duration: duration}, false, false)
		require.NoError(t, err)
		assert.Equal(t, VideoCapVariant(1), res.Variant)
		assert.Contains(t, res.Message, "capped")

		info, err := os.Stat(out)
		require.NoError(t, err)
		assert.LessOrEqual(t, info.Size(), int64(1024*1024))

		// ~1 Mbps of budget lands on the 960 rung.
		meta, err := ReadVideoMetadata(out)
		require.NoError(t, err)
		assert.Equal(t, 960, meta.Width)
		assert.Equal(t, 540, meta.Height)
	})

	t.Run("a clip under the cap is the default encode", func(t *testing.T) {
		plain := filepath.Join(t.TempDir(), "plain.mp4")
		_, err := TranscodeVideo(filepath.Join("testdata", "landscape.mov"), plain, TranscodeOptions{}, false, false)
		require.NoError(t, err)

		out := filepath.Join(t.TempDir(), "out.mp4")
		res, err := TranscodeVideo(filepath.Join("testdata", "landscape.mov"), out, TranscodeOptions{MaxMB: 25, Duration: 1}, false, false)
		require.NoError(t, err)
		assert.Empty(t, res.Variant, "a clip that fits is stamped as the default")
		assert.NotContains(t, res.Message, "capped")

		a, err := os.ReadFile(plain)
		require.NoError(t, err)
		b, err := os.ReadFile(out)
		require.NoError(t, err)
		assert.Equal(t, a, b, "a cap the clip fits under must not change its bytes")
	})

	t.Run("a clip too long to fit fails and writes nothing", func(t *testing.T) {
		// A pretend hour-long duration gives a budget no rung can use.
		out := filepath.Join(t.TempDir(), "out.mp4")
		_, err := TranscodeVideo(src, out, TranscodeOptions{MaxMB: 1, Duration: 3600}, false, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "-max-video-mb 1")
		assert.Contains(t, err.Error(), "trim")
		assertNothingWritten(t, out)
	})

	t.Run("an unknown duration over the cap fails", func(t *testing.T) {
		// No duration means no plan, and the default encode is over the cap.
		out := filepath.Join(t.TempDir(), "out.mp4")
		_, err := TranscodeVideo(src, out, TranscodeOptions{MaxMB: 1}, false, false)
		require.Error(t, err)
		assertNothingWritten(t, out)
	})
}
