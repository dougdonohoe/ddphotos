package photogen

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dougdonohoe/ddphotos/pkg/exit"
)

func newTestProcessor(t *testing.T, photos []*Photo) *AlbumProcessor {
	t.Helper()
	cfg := &Config{
		OutputRoot: t.TempDir(),
		SiteID:     "test",
		Warn:       &WarnCollector{},
	}
	ac := &AlbumConfig{Slug: "test-album", Name: "Test Album"}
	ap := NewAlbumProcessor(cfg, ac)
	ap.Photos = photos
	return ap
}

func TestResizePhotos_Success(t *testing.T) {
	ap := newTestProcessor(t, []*Photo{
		{FileName: "landscape-1.jpg", AbsolutePath: filepath.Join("testdata", "landscape-1.jpg")},
	})

	err := ap.ResizePhotos()
	require.NoError(t, err)

	// Both size variants should have been written.
	for _, size := range AllSizes() {
		outPath := ap.OutputPath(string(size), "landscape-1.webp")
		_, statErr := os.Stat(outPath)
		assert.NoError(t, statErr, "expected output file for size %s", size)
	}
}

func TestResizePhotos_SkipExisting(t *testing.T) {
	ap := newTestProcessor(t, []*Photo{
		{FileName: "landscape-1.jpg", AbsolutePath: filepath.Join("testdata", "landscape-1.jpg")},
	})

	// First run writes files.
	require.NoError(t, ap.ResizePhotos())

	// Second run should skip without error.
	err := ap.ResizePhotos()
	require.NoError(t, err)
}

// TestResizePhotos_SkipExistingWithoutReadingSource proves the skip happens before any
// work is dispatched: the source file is removed after the first run, so a second run
// that still tried to open it would fail.
func TestResizePhotos_SkipExistingWithoutReadingSource(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "landscape-1.jpg")
	data, err := os.ReadFile(filepath.Join("testdata", "landscape-1.jpg"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(src, data, 0644))

	ap := newTestProcessor(t, []*Photo{{FileName: "landscape-1.jpg", AbsolutePath: src}})
	require.NoError(t, ap.ResizePhotos())

	require.NoError(t, os.Remove(src))
	assert.NoError(t, ap.ResizePhotos(), "existing outputs must be skipped without opening the source")
}

// writeFixtureAs copies a testdata file to dst, replacing whatever is there. This is what a
// sync does when an asset changes upstream, or a new asset reuses a removed one's name.
func writeFixtureAs(t *testing.T, dst, fixture string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", fixture))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(dst, data, 0644))
}

// readOutputs returns the contents of each path, so a test can tell a re-render from a skip.
func readOutputs(t *testing.T, paths ...string) [][]byte {
	t.Helper()
	out := make([][]byte, 0, len(paths))
	for _, p := range paths {
		data, err := os.ReadFile(p)
		require.NoError(t, err)
		out = append(out, data)
	}
	return out
}

// photoOutputs returns every webp a still named filename produces, built literally for the
// same reason as videoOutputs.
func photoOutputs(ap *AlbumProcessor, filename string) []string {
	stem := strings.TrimSuffix(filename, filepath.Ext(filename))
	paths := make([]string, 0, len(AllSizes()))
	for _, size := range AllSizes() {
		paths = append(paths, ap.OutputPath(string(size), stem+".webp"))
	}
	return paths
}

// rerun resizes the same photos again against the same output and config, as the next
// photogen run would.
func rerun(t *testing.T, ap *AlbumProcessor) {
	t.Helper()
	next := NewAlbumProcessor(ap.Config, ap.AlbumConfig)
	next.Photos = ap.Photos
	require.NoError(t, next.ResizePhotos())
}

// Output names come from the source name, so new bytes under an existing name (an asset
// edited upstream, or a new asset reusing a removed one's name) used to find the old
// webps in place and keep them.
func TestResizePhotos_ReplacedSourceIsRegenerated(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "photo.jpg")
	writeFixtureAs(t, src, "landscape-1.jpg")

	ap := newTestProcessor(t, []*Photo{{FileName: "photo.jpg", AbsolutePath: src}})
	ap.Config.MetaCache = NewMetaCache(filepath.Join(dir, MetaCacheFileName))
	require.NoError(t, ap.ResizePhotos())
	outputs := photoOutputs(ap, "photo.jpg")
	first := readOutputs(t, outputs...)

	writeFixtureAs(t, src, "portrait-1.jpg")
	rerun(t, ap)
	second := readOutputs(t, outputs...)
	for i, p := range outputs {
		assert.False(t, bytes.Equal(first[i], second[i]), "a replaced source must be re-rendered: %s", p)
	}

	// And once re-rendered, it is up to date again.
	before, err := os.Stat(outputs[0])
	require.NoError(t, err)
	rerun(t, ap)
	after, err := os.Stat(outputs[0])
	require.NoError(t, err)
	assert.Equal(t, before.ModTime(), after.ModTime(), "an unchanged source must not be re-rendered")
}

// Outputs written before the cache tracked them (or after it was deleted) have no stamp.
// They are trusted and stamped rather than re-rendered, so upgrading does not redo every
// photo and video on the site; from then on a replaced source is caught.
func TestResizePhotos_UnstampedOutputsAreAdopted(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "photo.jpg")
	writeFixtureAs(t, src, "landscape-1.jpg")

	ap := newTestProcessor(t, []*Photo{{FileName: "photo.jpg", AbsolutePath: src}})
	require.NoError(t, ap.ResizePhotos()) // no cache: nothing stamped
	outputs := photoOutputs(ap, "photo.jpg")
	first := readOutputs(t, outputs...)
	stat, err := os.Stat(outputs[0])
	require.NoError(t, err)

	ap.Config.MetaCache = NewMetaCache(filepath.Join(dir, MetaCacheFileName))
	rerun(t, ap)
	after, err := os.Stat(outputs[0])
	require.NoError(t, err)
	assert.Equal(t, stat.ModTime(), after.ModTime(), "an existing output must be adopted, not re-rendered")

	writeFixtureAs(t, src, "portrait-1.jpg")
	rerun(t, ap)
	second := readOutputs(t, outputs...)
	for i, p := range outputs {
		assert.False(t, bytes.Equal(first[i], second[i]), "an adopted output must still catch a replaced source: %s", p)
	}
}

func TestResizePhotos_DryRun(t *testing.T) {
	ap := newTestProcessor(t, []*Photo{
		{FileName: "landscape-1.jpg", AbsolutePath: filepath.Join("testdata", "landscape-1.jpg")},
	})
	ap.Config.DryRun = true

	err := ap.ResizePhotos()
	require.NoError(t, err)

	// No files should have been written.
	for _, size := range AllSizes() {
		outPath := ap.OutputPath(string(size), "landscape-1.webp")
		_, statErr := os.Stat(outPath)
		assert.True(t, os.IsNotExist(statErr), "expected no output file for size %s in dry-run", size)
	}
}

func TestResizePhotos_ErrorOnBadInput(t *testing.T) {
	ap := newTestProcessor(t, []*Photo{
		{FileName: "missing.jpg", AbsolutePath: "/nonexistent/missing.jpg"},
	})

	err := ap.ResizePhotos()
	// require, not assert: assert records the failure and carries on, so a nil error here
	// would panic on the next line instead of reporting what actually went wrong.
	require.Error(t, err)
	assert.Contains(t, err.Error(), "resize")
}

func TestResizePhotos_Empty(t *testing.T) {
	ap := newTestProcessor(t, []*Photo{})
	err := ap.ResizePhotos()
	require.NoError(t, err)
}

// newTestVideo returns a Photo for a committed video fixture, shaped the way
// collectPhotosRecursive and fillMetadata would leave it.
func newTestVideo(t *testing.T, filename string) *Photo {
	t.Helper()
	path := filepath.Join("testdata", filename)
	meta, err := ReadMediaMetadata(path)
	require.NoError(t, err)
	return &Photo{FileName: filename, AbsolutePath: path, IsVideo: true, PhotoMetadata: meta}
}

// videoOutputs returns the MP4 and every poster path a video should produce.
//
// The names are built literally rather than by calling Config.PhotoOutputName: deriving
// the expectation from the function under test would only prove that ResizePhotos and
// this helper agree, not that either is right. newTestProcessor builds an unencrypted
// config, so the stem is simply the source name with its extension replaced.
func videoOutputs(ap *AlbumProcessor, filename string) (string, []string) {
	stem := strings.TrimSuffix(filename, filepath.Ext(filename))
	mp4 := ap.OutputPath(VideoDirName, stem+".mp4")
	posters := make([]string, 0, len(AllSizes()))
	for _, size := range AllSizes() {
		posters = append(posters, ap.OutputPath(string(size), stem+".webp"))
	}
	return mp4, posters
}

func TestResizePhotos_Video(t *testing.T) {
	requireVideoTools(t)

	ap := newTestProcessor(t, []*Photo{newTestVideo(t, "landscape.mov")})
	require.NoError(t, ap.ResizePhotos())

	// A video expands to three outputs, not the two a still produces: the transcoded MP4
	// plus a poster at every image size.
	mp4, posters := videoOutputs(ap, "landscape.mov")
	assert.FileExists(t, mp4)
	for _, p := range posters {
		assert.FileExists(t, p, "poster should be written for every size")
	}

	// The MP4 is a real transcode, not a copy of the .mov.
	meta, err := ReadVideoMetadata(mp4)
	require.NoError(t, err)
	assert.Positive(t, meta.Duration)
}

// TestResizePhotos_VideoTracksFilesForClean is the highest-stakes test here. Every video
// output must go through Config.TrackFile whether it needed writing, because
// CleanOutputDir deletes anything under a processed album that is not in that set. A
// regression does not fail a run: it silently deletes the user's transcoded videos and
// posters on the next -clean, and the only symptom is a slow rebuild.
func TestResizePhotos_VideoTracksFilesForClean(t *testing.T) {
	requireVideoTools(t)

	ap := newTestProcessor(t, []*Photo{newTestVideo(t, "landscape.mov")})
	ap.Config.InitClean()
	require.NoError(t, ap.ResizePhotos())

	mp4, posters := videoOutputs(ap, "landscape.mov")
	expected := ap.Config.ExpectedFiles()
	assert.True(t, expected[mp4], "the mp4 must be tracked: %s", mp4)
	for _, p := range posters {
		assert.True(t, expected[p], "poster must be tracked: %s", p)
	}

	// Prove it end to end rather than trusting the map: a real clean must leave them.
	siteDir := filepath.Join(ap.Config.OutputRoot, ap.Config.SiteID)
	require.NoError(t, CleanOutputDir(siteDir, []string{ap.AlbumConfig.Slug}, []string{ap.AlbumConfig.Slug}, expected, false, nil))
	assert.FileExists(t, mp4, "-clean must not delete the transcoded video")
	for _, p := range posters {
		assert.FileExists(t, p, "-clean must not delete a poster")
	}
}

// A second run must track the same files even though it writes nothing. This is the case
// that actually bites: the skip path is the one taken on every run after the first, so a
// TrackFile call misplaced inside the "needs writing" branch would pass the test above and
// still delete everything on the next -clean.
func TestResizePhotos_VideoTracksFilesWhenSkipped(t *testing.T) {
	requireVideoTools(t)

	photo := newTestVideo(t, "landscape.mov")
	ap := newTestProcessor(t, []*Photo{photo})
	require.NoError(t, ap.ResizePhotos())

	mp4, posters := videoOutputs(ap, "landscape.mov")
	mp4Before, err := os.Stat(mp4)
	require.NoError(t, err)

	// Re-run against the same output directory with clean tracking enabled.
	ap2 := NewAlbumProcessor(ap.Config, ap.AlbumConfig)
	ap2.Photos = []*Photo{photo}
	ap2.Config.InitClean()
	require.NoError(t, ap2.ResizePhotos())

	mp4After, err := os.Stat(mp4)
	require.NoError(t, err)
	assert.Equal(t, mp4Before.ModTime(), mp4After.ModTime(), "an up-to-date video must not be re-transcoded")

	expected := ap2.Config.ExpectedFiles()
	assert.True(t, expected[mp4], "a skipped mp4 must still be tracked")
	for _, p := range posters {
		assert.True(t, expected[p], "a skipped poster must still be tracked: %s", p)
	}
}

// A video is all-or-nothing: unlike a still, whose sizes are skipped independently, a
// missing poster has to redo the whole item because the poster frame comes from the source.
func TestResizePhotos_VideoRedoneWhenPosterMissing(t *testing.T) {
	requireVideoTools(t)

	photo := newTestVideo(t, "landscape.mov")
	ap := newTestProcessor(t, []*Photo{photo})
	require.NoError(t, ap.ResizePhotos())

	_, posters := videoOutputs(ap, "landscape.mov")
	require.NoError(t, os.Remove(posters[0]))

	ap2 := NewAlbumProcessor(ap.Config, ap.AlbumConfig)
	ap2.Photos = []*Photo{photo}
	require.NoError(t, ap2.ResizePhotos())
	assert.FileExists(t, posters[0], "a missing poster must be regenerated")
}

// -max-video-mb decides what is up to date with the cache stamp and the file's size, so
// adding a cap redoes only clips over it and changing or dropping one redoes only the clips
// it capped. Each case would otherwise re-transcode a whole site's video, or none of it.
func TestVideoUpToDate_MaxVideoMB(t *testing.T) {
	requireVideoTools(t)

	dir := t.TempDir()
	photo := newTestVideo(t, "landscape.mov")
	ap := newTestProcessor(t, []*Photo{photo})
	ap.Config.MetaCache = NewMetaCache(filepath.Join(dir, MetaCacheFileName))
	require.NoError(t, ap.ResizePhotos())
	mp4, _ := videoOutputs(ap, "landscape.mov")
	cache := ap.Config.MetaCache

	ap.Config.MaxVideoMB = 1
	assert.True(t, ap.videoUpToDate(mp4, photo), "a default encode under a new cap needs no redo")

	// Swap in a file over the cap under the same stamp, as a long clip would have.
	require.NoError(t, os.WriteFile(mp4, make([]byte, 1024*1024+1), 0o644))
	assert.False(t, ap.videoUpToDate(mp4, photo), "a default encode over a new cap must be redone")

	cache.RecordDerived(mp4, photo.AbsolutePath, VideoCapVariant(1))
	assert.True(t, ap.videoUpToDate(mp4, photo), "capped under this cap is up to date")

	ap.Config.MaxVideoMB = 2
	assert.False(t, ap.videoUpToDate(mp4, photo), "a changed cap must redo a capped clip")

	ap.Config.MaxVideoMB = 0
	assert.False(t, ap.videoUpToDate(mp4, photo), "dropping the cap must redo a capped clip")

	ap.Config.MaxVideoMB = 1
	ap.Config.Force = true
	assert.False(t, ap.videoUpToDate(mp4, photo), "-force redoes everything")
}

// The video counterpart of TestResizePhotos_ReplacedSourceIsRegenerated: both the MP4 and
// the posters are named after the source, so both have to notice new bytes.
func TestResizePhotos_VideoReplacedSourceIsRegenerated(t *testing.T) {
	requireVideoTools(t)

	dir := t.TempDir()
	src := filepath.Join(dir, "clip.mov")
	writeFixtureAs(t, src, "landscape.mov")
	video := func() *Photo {
		meta, err := ReadMediaMetadata(src)
		require.NoError(t, err)
		return &Photo{FileName: "clip.mov", AbsolutePath: src, IsVideo: true, PhotoMetadata: meta}
	}

	ap := newTestProcessor(t, []*Photo{video()})
	ap.Config.MetaCache = NewMetaCache(filepath.Join(dir, MetaCacheFileName))
	require.NoError(t, ap.ResizePhotos())
	mp4, posters := videoOutputs(ap, "clip.mov")
	outputs := append([]string{mp4}, posters...)
	first := readOutputs(t, outputs...)

	writeFixtureAs(t, src, "portrait-rotated.mov")
	ap.Photos = []*Photo{video()}
	rerun(t, ap)
	second := readOutputs(t, outputs...)
	for i, p := range outputs {
		assert.False(t, bytes.Equal(first[i], second[i]), "a replaced video must be redone: %s", p)
	}
}

func TestResizePhotos_VideoDryRun(t *testing.T) {
	requireVideoTools(t)

	ap := newTestProcessor(t, []*Photo{newTestVideo(t, "landscape.mov")})
	ap.Config.DryRun = true
	require.NoError(t, ap.ResizePhotos())

	mp4, posters := videoOutputs(ap, "landscape.mov")
	assert.NoFileExists(t, mp4, "dry run must not transcode")
	for _, p := range posters {
		assert.NoFileExists(t, p, "dry run must not write a poster")
	}
}

// TestResizePhotos_MixedAlbum covers the split in ResizePhotos: stills go to the resize
// workers and videos to their own lower-concurrency pool, and both must complete.
func TestResizePhotos_MixedAlbum(t *testing.T) {
	requireVideoTools(t)

	ap := newTestProcessor(t, []*Photo{
		{FileName: "landscape-1.jpg", AbsolutePath: filepath.Join("testdata", "landscape-1.jpg")},
		newTestVideo(t, "landscape.mov"),
	})
	require.NoError(t, ap.ResizePhotos())

	for _, size := range AllSizes() {
		assert.FileExists(t, ap.OutputPath(string(size), "landscape-1.webp"))
	}
	mp4, posters := videoOutputs(ap, "landscape.mov")
	assert.FileExists(t, mp4)
	for _, p := range posters {
		assert.FileExists(t, p)
	}
}

// --- interruption and early cancellation ---------------------------------------------
//
// These cover the two ways a worker pool can stop before the queue is empty. Both used to
// be silent: an interrupted pool returned nil, and a failed pool let its siblings finish
// every remaining item.

// A pool that stops because exit was requested must say so. Returning nil let Process go
// on to write an index.json describing WebPs that were never generated, and let photogen
// exit 0, so a wrapper script (photogen && deploy) shipped a broken album.
func TestResizePhotos_InterruptedReturnsError(t *testing.T) {
	ap := newTestProcessor(t, []*Photo{
		{FileName: "landscape-1.jpg", AbsolutePath: filepath.Join("testdata", "landscape-1.jpg")},
	})

	exit.SetExitRequested()
	t.Cleanup(exit.ClearExitRequested)

	require.ErrorIs(t, ap.ResizePhotos(), ErrInterrupted)

	for _, size := range AllSizes() {
		assert.NoFileExists(t, ap.OutputPath(string(size), "landscape-1.webp"),
			"an interrupted run must not have written %s", size)
	}
}

// The video pool has the same interrupt path as the photo pool and needs its own case: an
// album of nothing but videos leaves the photo pool empty, so only runVideoWorkers runs.
func TestResizePhotos_VideoInterruptedReturnsError(t *testing.T) {
	requireVideoTools(t)

	ap := newTestProcessor(t, []*Photo{newTestVideo(t, "landscape.mov")})

	exit.SetExitRequested()
	t.Cleanup(exit.ClearExitRequested)

	require.ErrorIs(t, ap.ResizePhotos(), ErrInterrupted)

	mp4, posters := videoOutputs(ap, "landscape.mov")
	assert.NoFileExists(t, mp4, "an interrupted run must not have transcoded")
	for _, p := range posters {
		assert.NoFileExists(t, p, "an interrupted run must not have written a poster")
	}
}

// Process must not write the album index when the resize was cut short, because the index
// lists every photo whether its WebPs exist. This is the end-to-end form of the
// bug: the pool's return value only matters because Process keys off it.
func TestProcess_InterruptedDoesNotWriteIndex(t *testing.T) {
	srcDir := t.TempDir()
	copyFixture(t, srcDir, "landscape-1.jpg")
	copyFixture(t, srcDir, "portrait-1.jpg")

	cfg := &Config{
		OutputRoot: t.TempDir(),
		SiteID:     "test",
		Resize:     true,
		Index:      true,
		Warn:       &WarnCollector{},
	}
	ap := NewAlbumProcessor(cfg, &AlbumConfig{Slug: "test-album", Name: "Test Album", Path: srcDir})

	exit.SetExitRequested()
	t.Cleanup(exit.ClearExitRequested)

	require.ErrorIs(t, ap.Process(1, 1), ErrInterrupted)
	assert.NoFileExists(t, ap.OutputPath("index.json"), "a half-resized album must not get an index")
	assert.NoFileExists(t, ap.OutputPath("cover.jpg"), "a half-resized album must not get a cover")
}

// After one item fails, the siblings should stop rather than work through the rest of the
// queue. The queue is pre-filled and closed, so nothing else used to interrupt them: on a
// video-heavy album that is minutes of transcoding whose output is thrown away.
func TestResizePhotos_StopsRemainingWorkersAfterError(t *testing.T) {
	dir := t.TempDir()
	src := copyFixture(t, dir, "landscape-1.jpg")

	// The missing file is first, so it heads the pre-filled queue and fails on open long
	// before any real resize finishes. Everything behind it is work the pool should drop.
	const good = 30
	photos := []*Photo{{FileName: "missing.jpg", AbsolutePath: filepath.Join(dir, "missing.jpg")}}
	for i := range good {
		photos = append(photos, &Photo{FileName: fmt.Sprintf("good-%02d.jpg", i), AbsolutePath: src})
	}

	ap := newTestProcessor(t, photos)
	// More workers than the failing photo has items. One photo expands to one item per
	// size, so with only len(AllSizes()) workers every one of them would pick up a failing
	// item and the pool would empty itself: the test would pass without proving anything.
	ap.Config.NumWorkers = 2 * len(AllSizes())

	require.Error(t, ap.ResizePhotos())

	written := 0
	for _, p := range photos[1:] {
		for _, size := range AllSizes() {
			if _, err := os.Stat(ap.OutputPath(string(size), strings.TrimSuffix(p.FileName, ".jpg")+".webp")); err == nil {
				written++
			}
		}
	}
	// 60 items sit behind the failure. The surviving workers finish whatever was already
	// in flight and then see the cancel, so a few stragglers are expected; draining the
	// whole queue is the regression (and took 11s of thrown-away work when measured).
	assert.Less(t, written, 10, "workers must stop after the first error, not drain the queue (wrote %d of %d)",
		written, good*len(AllSizes()))
}

// Sites built before the conversion to sRGB have outputs stamped (or adopted) at
// ColorVersion 0. A re-run must redo exactly the photos whose source needs conversion,
// with nobody passing -force, and leave every other photo alone.
func TestResizePhotos_PreColorOutputsOfWideGamutSourcesAreRedone(t *testing.T) {
	dir := t.TempDir()
	adobe := filepath.Join(dir, "adobe.jpg")
	srgb := filepath.Join(dir, "srgb.jpg")
	writeFixtureAs(t, adobe, "no-create-date.jpg")
	writeFixtureAs(t, srgb, "landscape-1.jpg")

	photo := func(name, path string) *Photo {
		meta, err := ReadPhotoMetadata(path)
		require.NoError(t, err)
		return &Photo{FileName: name, AbsolutePath: path, PhotoMetadata: meta}
	}
	ap := newTestProcessor(t, []*Photo{photo("adobe.jpg", adobe), photo("srgb.jpg", srgb)})
	ap.Config.MetaCache = NewMetaCache(filepath.Join(dir, MetaCacheFileName))
	require.NoError(t, ap.ResizePhotos())

	// Turn the run into one from before the pipeline, with old mtimes to tell a rewrite by.
	past := time.Now().Add(-time.Hour).Truncate(time.Second)
	outputs := append(photoOutputs(ap, "adobe.jpg"), photoOutputs(ap, "srgb.jpg")...)
	for _, p := range outputs {
		entry := ap.Config.MetaCache.derived[ap.Config.MetaCache.derivedKey(p)]
		entry.ColorVersion = 0
		ap.Config.MetaCache.derived[ap.Config.MetaCache.derivedKey(p)] = entry
		require.NoError(t, os.Chtimes(p, past, past))
	}

	rewritten := func(paths ...string) []bool {
		out := make([]bool, len(paths))
		for i, p := range paths {
			stat, err := os.Stat(p)
			require.NoError(t, err)
			out[i] = !stat.ModTime().Equal(past)
		}
		return out
	}

	rerun(t, ap)
	assert.Equal(t, []bool{true, true}, rewritten(photoOutputs(ap, "adobe.jpg")...), "Adobe RGB outputs are redone")
	assert.Equal(t, []bool{false, false}, rewritten(photoOutputs(ap, "srgb.jpg")...), "sRGB outputs are left alone")

	for _, p := range outputs {
		require.NoError(t, os.Chtimes(p, past, past))
	}
	rerun(t, ap)
	assert.Equal(t, []bool{false, false, false, false}, rewritten(outputs...), "once redone, nothing more to do")
}

func TestResizePhotos_WarnsAboutUnconvertibleNCLX(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "hdr.jpg")
	writeFixtureAs(t, src, "landscape-1.jpg")
	hdr := &Photo{FileName: "hdr.jpg", AbsolutePath: src,
		PhotoMetadata: &PhotoMetadata{ColorProfile: "other: nclx HDR 9/16/9"}}

	ap := newTestProcessor(t, []*Photo{hdr})
	ap.Config.MetaCache = NewMetaCache(filepath.Join(dir, MetaCacheFileName))
	require.NoError(t, ap.ResizePhotos())
	require.Len(t, ap.Config.Warn.warnings, 1, "one warning per photo, not per size")
	assert.Contains(t, ap.Config.Warn.warnings[0], "hdr.jpg (nclx HDR 9/16/9)")

	rerun(t, ap)
	assert.Len(t, ap.Config.Warn.warnings, 1, "and only when it is written")
}
