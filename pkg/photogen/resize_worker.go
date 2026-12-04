package photogen

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// resizeWork represents a single resize operation: one photo at one size.
type resizeWork struct {
	photo      *Photo
	size       ImageSize
	outputPath string
	photoIndex int
	totalCount int
}

// videoWork represents the full set of outputs for one source video: the transcoded MP4
// plus the poster stills. Unlike a photo, whose variants are independent, a video's poster
// frame must be extracted once and then fed to every image size, so the three outputs are
// kept together as one unit of work rather than fanned out.
type videoWork struct {
	photo       *Photo
	videoPath   string
	posterPaths map[ImageSize]string
	needVideo   bool // the MP4 is missing or stale
	needPoster  bool // at least one poster is missing or stale
	photoIndex  int
	totalCount  int
}

// ResizePhotos generates resized variants for all photos in the album using
// concurrent goroutines. The number of workers is determined by Config.Workers().
// Output: outputRoot/albums/[album-slug]/[size]/[filename].webp
// Videos additionally produce outputRoot/albums/[album-slug]/video/[filename].mp4
func (ap *AlbumProcessor) ResizePhotos() error {
	// Build list of work, skipping variants that are up to date. Filtering here avoids
	// dispatching a goroutine and printing a line for every up-to-date file, which is the
	// bulk of the work on a re-run. Up to date means the output exists and was made from
	// the source's current bytes (OutputUpToDate), so a source replaced under the same
	// name is redone, and with the color pipeline the source needs.
	cache := ap.Config.MetaCache
	upToDateFor := func(outPath string, photo *Photo, variant string) bool {
		return !ap.Config.Force && cache.OutputUpToDate(outPath, photo.AbsolutePath, variant, photo.colorProfile())
	}
	sizes := AllSizes()
	items := make([]resizeWork, 0, len(ap.Photos)*len(sizes))
	videos := make([]videoWork, 0)
	upToDate := 0
	colorFixes := map[*Photo]struct{}{}    // re-rendered only to convert them to sRGB
	unconvertible := map[*Photo]struct{}{} // written with an nclx tag photogen cannot convert

	for i, photo := range ap.Photos {
		if photo.IsVideo {
			vw := videoWork{
				photo: photo,
				// Derived from the source filename rather than from an already-.mp4 name,
				// so an encrypted album hashes the same stem as the poster stills.
				videoPath:   ap.OutputPath(VideoDirName, ap.photoOutputName(photo, ".mp4")),
				posterPaths: make(map[ImageSize]string, len(sizes)),
				photoIndex:  i + 1,
				totalCount:  len(ap.Photos),
			}
			// Tracked whether they need writing, so -clean keeps existing files.
			ap.Config.TrackFile(vw.videoPath)
			vw.needVideo = !ap.videoUpToDate(vw.videoPath, photo)
			for _, size := range sizes {
				p := ap.OutputPath(string(size), ap.photoOutputName(photo, ".webp"))
				ap.Config.TrackFile(p)
				vw.posterPaths[size] = p
				// Every poster is checked, not just until one is stale, so each one without
				// a stamp gets adopted on this run. The variant redoes the posters when
				// the photogen.txt offset changes, which the source's stamp cannot see.
				if !upToDateFor(p, photo, posterVariant(photo)) {
					vw.needPoster = true
				}
			}
			if vw.needVideo || vw.needPoster {
				videos = append(videos, vw)
			} else {
				upToDate += len(sizes) + 1
			}
			continue
		}

		for _, size := range sizes {
			outPath := ap.OutputPath(string(size), ap.photoOutputName(photo, ".webp"))
			// Tracked whether it needs writing, so -clean keeps existing files.
			ap.Config.TrackFile(outPath)
			if upToDateFor(outPath, photo, "") {
				upToDate++
				continue
			}
			if !ap.Config.Force && cache.NeedsColorUpdate(outPath, photo.AbsolutePath, photo.colorProfile()) {
				colorFixes[photo] = struct{}{}
			}
			if strings.HasPrefix(photo.colorProfile(), colorPrefixOther+"nclx") {
				unconvertible[photo] = struct{}{}
			}
			items = append(items, resizeWork{
				photo:      photo,
				size:       size,
				outputPath: outPath,
				photoIndex: i + 1,
				totalCount: len(ap.Photos),
			})
		}
	}

	// Do work using numWorkers goroutines
	numWorkers := ap.Config.Workers()
	fmt.Printf("  Resizing %d photos (%d items, %d videos, %d workers, %d up to date)...\n",
		len(ap.Photos), len(items), len(videos), numWorkers, upToDate)
	ap.reportColor(colorFixes, unconvertible)

	if len(items) == 0 && len(videos) == 0 {
		return nil
	}

	if err := ap.runResizeWorkers(items, numWorkers); err != nil {
		return err
	}
	return ap.runVideoWorkers(videos, numWorkers)
}

// reportColor explains color-driven work: photos re-rendered though nobody touched them,
// because they were written before the conversion to sRGB, and photos whose nclx tag
// photogen leaves alone. The second is warned once per write rather than once per read
// of the metadata, which the cache would show only on the first run.
func (ap *AlbumProcessor) reportColor(fixes, unconvertible map[*Photo]struct{}) {
	if len(fixes) > 0 {
		counts := map[string]int{}
		for p := range fixes {
			counts[strings.TrimPrefix(p.colorProfile(), colorPrefixICC)]++
		}
		names := make([]string, 0, len(counts))
		for name := range counts {
			names = append(names, name)
		}
		sort.Strings(names)
		parts := make([]string, 0, len(names))
		for _, name := range names {
			parts = append(parts, fmt.Sprintf("%s x%d", name, counts[name]))
		}
		noun := "photos"
		if len(fixes) == 1 {
			noun = "photo"
		}
		fmt.Printf("  Re-rendering %d %s for color correction (%s)\n", len(fixes), noun, strings.Join(parts, ", "))
	}

	paths := make([]string, 0, len(unconvertible))
	for p := range unconvertible {
		paths = append(paths, fmt.Sprintf("%s (%s)", p.AbsolutePath, strings.TrimPrefix(p.colorProfile(), colorPrefixOther)))
	}
	sort.Strings(paths)
	for _, p := range paths {
		ap.warnf("  WARN: %s: color tag photogen cannot convert to sRGB, colors may be off\n", p)
	}
}

func (ap *AlbumProcessor) runResizeWorkers(items []resizeWork, numWorkers int) error {
	return runPool(items, numWorkers, func(workerID int, item resizeWork) error {
		if !ap.Config.DryRun {
			fmt.Printf("    [w%d] %d/%d resizing: %s (%s)...\n",
				workerID, item.photoIndex, item.totalCount, item.outputPath, item.size)
		}
		start := time.Now()
		// Forced because ResizePhotos only queues what needs writing, which includes an
		// existing output whose source has been replaced.
		result, err := ResizeImage(
			item.photo.AbsolutePath,
			item.outputPath,
			item.size,
			true,
			ap.Config.DryRun,
		)
		if err != nil {
			return fmt.Errorf("resize %s to %s: %w", item.photo.AbsolutePath, item.size, err)
		}
		if result.Written {
			ap.Config.MetaCache.RecordDerived(item.outputPath, item.photo.AbsolutePath, "")
		}
		ap.printDone("w", workerID, item.photoIndex, item.totalCount, result, start)
		return nil
	})
}

// runVideoWorkers transcodes videos with its own, lower concurrency cap.
//
// ffmpeg is internally multithreaded and a transcode is orders of magnitude heavier than
// a WebP resize, so running Workers() of them saturates every core several times over and
// ends up slower than running fewer. Half the photo worker count, minimum one, keeps the
// machine responsive without leaving cores idle.
func (ap *AlbumProcessor) runVideoWorkers(videos []videoWork, numWorkers int) error {
	return runPool(videos, max(numWorkers/2, 1), ap.processVideo)
}

// videoUpToDate reports whether a video's MP4 needs no transcode under the current
// -max-video-mb cap. Either it was capped under this same cap, or it was made with the
// defaults and fits under the cap anyway (always true with no cap). So adding a cap redoes
// only the clips over it, and changing or dropping one redoes only the clips it capped.
func (ap *AlbumProcessor) videoUpToDate(mp4 string, photo *Photo) bool {
	if ap.Config.Force {
		return false
	}
	cache := ap.Config.MetaCache
	maxMB := ap.Config.MaxVideoMB
	if maxMB > 0 && cache.OutputUpToDate(mp4, photo.AbsolutePath, VideoCapVariant(maxMB), photo.colorProfile()) {
		return true
	}
	if !cache.OutputUpToDate(mp4, photo.AbsolutePath, "", photo.colorProfile()) {
		return false
	}
	if maxMB <= 0 {
		return true
	}
	info, err := os.Stat(mp4)
	return err == nil && info.Size() <= int64(maxMB)*1024*1024
}

// posterVariant is the cache variant a video poster is stamped with: empty for the default
// frame, so posters written before poster offsets existed stay up to date, and the
// photogen.txt offset otherwise. It is the value as written rather than as clamped to the
// clip, which at worst redoes a poster whose frame did not actually move.
func posterVariant(photo *Photo) string {
	o := photo.PosterOffset
	if o == nil {
		return ""
	}
	return "offset=" + strconv.FormatFloat(*o, 'f', -1, 64)
}

// processVideo produces the MP4 and the poster stills for one source video.
func (ap *AlbumProcessor) processVideo(workerID int, item videoWork) error {
	source := item.photo.AbsolutePath
	if item.needVideo {
		if !ap.Config.DryRun {
			fmt.Printf("    [v%d] %d/%d transcoding: %s (video)...\n",
				workerID, item.photoIndex, item.totalCount, item.videoPath)
		}
		start := time.Now()
		opts := TranscodeOptions{MaxMB: ap.Config.MaxVideoMB}
		if item.photo.PhotoMetadata != nil {
			opts.Duration = item.photo.Duration
		}
		// Forced for the same reason as the photo resize: a stale MP4 still exists.
		result, err := TranscodeVideo(source, item.videoPath, opts, true, ap.Config.DryRun)
		if err != nil {
			return fmt.Errorf("transcode %s: %w", source, err)
		}
		if result.Written {
			ap.Config.MetaCache.RecordDerived(item.videoPath, source, result.Variant)
		}
		ap.printDone("v", workerID, item.photoIndex, item.totalCount, result, start)

		// Under a cap, TranscodeVideo has already failed any clip over it.
		if ap.Config.MaxVideoMB == 0 {
			if warn := VideoOversizeWarning(item.videoPath); warn != "" {
				ap.warnf("  WARN: %s\n", warn)
			}
		}
	}

	// The poster is extracted once to a temporary JPEG and then run through the ordinary
	// image pipeline, so it picks up the same WebP quality ladder and metadata stripping
	// as every other image in the album rather than needing a parallel implementation.
	if !item.needPoster {
		return nil
	}

	if ap.Config.DryRun {
		for _, size := range AllSizes() {
			fmt.Printf("    [v%d] %d/%d DRYRUN: would write %s (%s poster)\n",
				workerID, item.photoIndex, item.totalCount, item.posterPaths[size], size)
		}
		return nil
	}

	tmpDir, err := os.MkdirTemp("", "ddphotos-poster-")
	if err != nil {
		return fmt.Errorf("create temp dir for poster: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	duration := 0.0
	if item.photo.PhotoMetadata != nil {
		duration = item.photo.Duration
	}
	posterJPEG := filepath.Join(tmpDir, "poster.jpg")
	offset := PosterOffset(duration, item.photo.PosterOffset)
	fmt.Printf("    [v%d] %d/%d extracting poster at %.3fs: %s...\n",
		workerID, item.photoIndex, item.totalCount, offset, source)
	start := time.Now()
	if err := ExtractPoster(source, posterJPEG, offset); err != nil {
		return err
	}
	fmt.Printf("    [v%d] %d/%d extracted poster: %s in %s\n",
		workerID, item.photoIndex, item.totalCount, source, took(start))

	for _, size := range AllSizes() {
		outPath := item.posterPaths[size]
		fmt.Printf("    [v%d] %d/%d resizing: %s (%s poster)...\n",
			workerID, item.photoIndex, item.totalCount, outPath, size)
		start := time.Now()
		res, err := ResizeImage(posterJPEG, outPath, size, true, false)
		if err != nil {
			return fmt.Errorf("poster %s to %s: %w", source, size, err)
		}
		// Stamped with the video, not the temporary JPEG: the video is what a later run
		// compares against.
		if res.Written {
			ap.Config.MetaCache.RecordDerived(outPath, source, posterVariant(item.photo))
		}
		ap.printDone("v", workerID, item.photoIndex, item.totalCount, res, start)
	}
	return nil
}

// printDone prints a worker's result line. Work that was actually done gets its duration,
// which pairs it with the start line printed before it; a dry run's instant "would write"
// has no start line and no duration.
func (ap *AlbumProcessor) printDone(kind string, workerID, index, total int, r *ResizeResult, start time.Time) {
	if r.Written {
		fmt.Printf("    [%s%d] %d/%d %s in %s\n", kind, workerID, index, total, r.Message, took(start))
		return
	}
	fmt.Printf("    [%s%d] %d/%d %s\n", kind, workerID, index, total, r.Message)
}
