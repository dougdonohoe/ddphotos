package photogen

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// allowedVideoExtensions are the source video containers photogen will transcode.
// Kept separate from allowedPhotoExtensions because the two are not interchangeable:
// a hero image, for instance, accepts photos only.
var allowedVideoExtensions = map[string]struct{}{
	".mov": {},
	".mp4": {},
	".m4v": {},
}

// VideoDirName is the album subdirectory holding transcoded MP4s, alongside grid/ and full/.
const VideoDirName = "video"

// Transcode settings. One rendition only: the source is always downscaled to fit
// videoMaxDimension on its long edge and re-encoded to H.264 + AAC in MP4.
//
// Re-encoding is not an optimization, it is a correctness requirement. Phone video is
// routinely HEVC in a .mov container, which does not play in Chrome or Firefox. H.264
// baseline-compatible MP4 is the only combination that plays everywhere without a fallback.
const (
	videoMaxDimension = 1280
	videoCRF          = "23"
	videoPreset       = "medium"
	videoAudioBitrate = "128k"
)

// videoSizeWarnBytes is the per-asset limit imposed by Cloudflare Pages. Exceeding it does
// not fail the run (other targets have no such limit), but it is warned about because the
// resulting deploy failure happens far away from here and gives no hint of the cause.
// With -max-video-mb set there is no warning: a clip over the cap fails the run.
const videoSizeWarnBytes = 25 * 1024 * 1024

// Capped encodes (-max-video-mb). A clip whose default encode is over the cap is encoded
// again with an x264 VBV ceiling (-maxrate/-bufsize) worked out from its duration, so the
// file fits by construction rather than by retrying until it does.
//
// The bound: a VBV decoder starts with at most a buffer's worth of bits and then refills
// at maxrate, so over T seconds the stream holds at most maxrate*T + bufsize. With bufsize
// set to one second of maxrate, sizing maxrate to cap/(T+1) keeps the video under the cap.
// videoCapHeadroom leaves room for the container and for AAC drifting above its nominal
// bitrate, which the audio reservation does not cover.
const (
	videoCapHeadroom   = 0.97
	videoAudioKbps     = 128 // videoAudioBitrate, as a number for the budget
	videoMinCappedKbps = 100 // below this even the smallest rung is unwatchable: give up
)

// videoCapRungs is the downscale ladder for capped encodes, largest first. A rung is used
// when the video bitrate budget reaches its floor; the last has none and takes the rest.
// Starving a large frame of bits looks far worse than a smaller, clean one, so each floor
// is about 0.05 bits per pixel for 16:9 at 30fps, the low end of what x264 makes watchable.
var videoCapRungs = []struct {
	maxDimension int
	minKbps      int
}{
	{videoMaxDimension, 1400},
	{960, 800},
	{720, 400},
	{480, 0},
}

// videoEncodePlan is the scaling and bitrate ceiling for one encode. MaxrateKbps of 0
// means no ceiling: plain CRF, the default encode.
type videoEncodePlan struct {
	maxDimension int
	maxrateKbps  int
}

var defaultVideoPlan = videoEncodePlan{maxDimension: videoMaxDimension}

// planCappedEncode works out the rung and bitrate ceiling that keep a clip of duration
// seconds under maxBytes. ok is false when it cannot: the duration is unknown, or the clip
// is so long that the budget is below videoMinCappedKbps.
func planCappedEncode(maxBytes int64, duration float64) (plan videoEncodePlan, ok bool) {
	if maxBytes <= 0 || duration <= 0 {
		return videoEncodePlan{}, false
	}
	totalKbps := float64(maxBytes) * 8 * videoCapHeadroom / (duration + 1) / 1000
	videoKbps := int(totalKbps) - videoAudioKbps
	if videoKbps < videoMinCappedKbps {
		return videoEncodePlan{}, false
	}
	for _, r := range videoCapRungs {
		if videoKbps >= r.minKbps {
			return videoEncodePlan{maxDimension: r.maxDimension, maxrateKbps: videoKbps}, true
		}
	}
	return videoEncodePlan{}, false // unreachable: the last rung has no floor
}

// VideoCapVariant is the cache variant of an MP4 encoded under a -max-video-mb cap of mb,
// so changing or dropping the cap redoes it. A clip that fit without capping is stamped
// with the default "" instead: its bytes are the same as with no cap at all.
func VideoCapVariant(mb int) string {
	if mb <= 0 {
		return ""
	}
	return "max-video-mb=" + strconv.Itoa(mb)
}

// TranscodeOptions are the per-clip inputs to TranscodeVideo beyond its paths.
type TranscodeOptions struct {
	// MaxMB caps the output size in MiB (-max-video-mb). 0 means no cap.
	MaxMB int
	// Duration is the source's length in seconds, which a capped encode is planned from.
	Duration float64
}

func (o TranscodeOptions) maxBytes() int64 {
	return int64(o.MaxMB) * 1024 * 1024
}

// posterMaxOffset caps how far into a clip the poster frame is taken. Short clips use their
// midpoint instead, so a 0.5s video does not try to seek past its own end.
const posterMaxOffset = 1.0

// posterEndMargin is how far before the end of a clip a configured poster offset is capped.
// Seeking to exactly the reported duration decodes no frame and ffmpeg fails with "Nothing
// was written"; 0.1s is a frame or more at any rate a phone records.
const posterEndMargin = 0.1

// ErrVideoToolsMissing is wrapped by every error caused by ffmpeg being unavailable.
// Callers pair it with VideoToolsHint to tell the user what to install. Docker users do
// not see it: ensureVideoTools runs DDPHOTOS_FFMPEG_INSTALLER and re-resolves in-process,
// so the install happens before an error is ever returned.
var ErrVideoToolsMissing = errors.New("ffmpeg tools unavailable")

// IsPhotoFile reports whether name has a supported still-image extension.
func IsPhotoFile(name string) bool {
	_, ok := allowedPhotoExtensions[strings.ToLower(filepath.Ext(name))]
	return ok
}

// IsVideoFile reports whether name has a supported video extension.
func IsVideoFile(name string) bool {
	_, ok := allowedVideoExtensions[strings.ToLower(filepath.Ext(name))]
	return ok
}

// IsMediaFile reports whether name is either a supported photo or a supported video.
func IsMediaFile(name string) bool {
	return IsPhotoFile(name) || IsVideoFile(name)
}

// videoTools holds resolved paths to the ffmpeg and ffprobe executables.
type videoTools struct {
	ffmpeg  string
	ffprobe string
}

var (
	videoToolsOnce sync.Once
	resolvedTools  videoTools
	resolvedErr    error
)

// ensureVideoTools locates ffmpeg and ffprobe, resolving them once per process and
// falling back to the on-demand installer when neither is present.
//
// Unexported along with videoTools: nothing outside this package needs the executable
// paths. What callers in cmd/ need is the failure, and they get it from the exported
// ErrVideoToolsMissing and VideoToolsHint.
//
// Search order:
//  1. DDPHOTOS_FFMPEG / DDPHOTOS_FFPROBE, explicit paths for anyone pinning a build.
//  2. DDPHOTOS_FFMPEG_DIR, the cache directory the Docker wrapper mounts as a named
//     volume so a download survives the container.
//  3. PATH, which is what a native `brew install ffmpeg` or `apt install ffmpeg` gives.
//
// ffmpeg is deliberately not bundled in the Docker image: the Debian package pulls in
// roughly 450MB of SDL2/X11 dependencies via ffplay, which every photo-only user would
// pay for. Shipping it would also make us a redistributor of a GPL libx264 build.
func ensureVideoTools() (videoTools, error) {
	videoToolsOnce.Do(func() {
		resolvedTools, resolvedErr = resolveVideoTools()
		if resolvedErr == nil {
			return
		}
		// Nothing on the system, but the environment may offer an installer. In Docker
		// the wrapper points DDPHOTOS_FFMPEG_INSTALLER at a script that downloads a
		// pinned static build into a mounted volume, so the fetch happens once per
		// machine and only for users who actually have video. The decision lives here
		// rather than in the shell because this is the first point at which anything
		// knows a video exists at all: a photo-only run never reaches it.
		if installed := runFFmpegInstaller(); installed {
			resolvedTools, resolvedErr = resolveVideoTools()
		}
	})
	return resolvedTools, resolvedErr
}

// runFFmpegInstaller runs DDPHOTOS_FFMPEG_INSTALLER if it points at an executable.
// Returns whether it ran successfully. Output is streamed so the user sees the download
// progress and understands why the run paused.
func runFFmpegInstaller() bool {
	installer := os.Getenv("DDPHOTOS_FFMPEG_INSTALLER")
	if installer == "" || !isExecutableFile(installer) {
		return false
	}
	fmt.Printf("\n  Video files found, but ffmpeg is not installed yet.\n")
	cmd := exec.Command(installer)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		// Deliberately a bare print rather than a WarnCollector warning. This runs inside
		// ensureVideoTools' sync.Once, which has no Config in reach, and a failed install
		// is never the only signal: resolution fails next, and every video then fails with
		// an error carrying VideoToolsHint.
		fmt.Printf("  WARN: ffmpeg install failed: %v\n", err)
		return false
	}
	fmt.Println()
	return true
}

func resolveVideoTools() (videoTools, error) {
	var t videoTools

	find := func(envExact, base string) string {
		if p := os.Getenv(envExact); p != "" {
			if isExecutableFile(p) {
				return p
			}
		}
		if dir := os.Getenv("DDPHOTOS_FFMPEG_DIR"); dir != "" {
			p := filepath.Join(dir, base)
			if isExecutableFile(p) {
				return p
			}
		}
		if p, err := exec.LookPath(base); err == nil {
			return p
		}
		return ""
	}

	t.ffmpeg = find("DDPHOTOS_FFMPEG", "ffmpeg")
	t.ffprobe = find("DDPHOTOS_FFPROBE", "ffprobe")

	var missing []string
	if t.ffmpeg == "" {
		missing = append(missing, "ffmpeg")
	}
	if t.ffprobe == "" {
		missing = append(missing, "ffprobe")
	}
	if len(missing) > 0 {
		return t, fmt.Errorf("%w: %s not found", ErrVideoToolsMissing, strings.Join(missing, " and "))
	}
	return t, nil
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return info.Mode()&0o111 != 0
}

// VideoToolsHint returns the actionable message shown when video files were found but
// ffmpeg is unavailable. Kept as one string so the Docker and native paths stay identical.
func VideoToolsHint() string {
	return "video files require ffmpeg and ffprobe, which were not found\n" +
		"    Docker:  ddphotos install-ffmpeg   (one-time download, cached in a Docker volume)\n" +
		"    macOS:   brew install ffmpeg\n" +
		"    Linux:   sudo apt-get install ffmpeg\n" +
		"    Or set DDPHOTOS_FFMPEG_DIR to a directory containing ffmpeg and ffprobe."
}

// ffprobeOutput is the subset of `ffprobe -show_streams -show_format -of json` we consume.
type ffprobeOutput struct {
	Streams []struct {
		CodecType string `json:"codec_type"`
		CodecName string `json:"codec_name"`
		Width     int    `json:"width"`
		Height    int    `json:"height"`
		SideData  []struct {
			Rotation *float64 `json:"rotation"`
		} `json:"side_data_list"`
	} `json:"streams"`
	Format struct {
		Duration string `json:"duration"`
		Tags     struct {
			CreationTime      string `json:"creation_time"`
			AppleCreationDate string `json:"com.apple.quicktime.creationdate"`
		} `json:"tags"`
	} `json:"format"`
}

// ReadVideoMetadata extracts canonical dimensions, orientation, duration and creation date
// from a video file using ffprobe.
//
// Dimensions are rotation-corrected. This is the subtlest part of video support: phone
// video stores a display matrix rather than rotated pixels, so ffprobe reports a portrait
// clip as 1920x1080 with a rotation of -90. Everything downstream is already correct
// without help (ffmpeg applies the matrix before the filter graph, so both the transcode
// and the extracted poster frame come out upright), which is exactly what makes this easy
// to miss: only the numbers written into index.json are wrong, and the symptom is a
// portrait video laid out as a landscape box in the justified grid.
func ReadVideoMetadata(path string) (*PhotoMetadata, error) {
	tools, err := ensureVideoTools()
	if err != nil {
		return nil, fmt.Errorf("%w\n    %s", err, VideoToolsHint())
	}

	out, err := exec.Command(tools.ffprobe,
		"-v", "error",
		"-show_streams",
		"-show_format",
		"-of", "json",
		path,
	).Output()
	if err != nil {
		return nil, fmt.Errorf("ffprobe %s: %w", path, describeExecErr(err))
	}

	var probe ffprobeOutput
	if err := json.Unmarshal(out, &probe); err != nil {
		return nil, fmt.Errorf("parse ffprobe output for %s: %w", path, err)
	}

	width, height, found := 0, 0, false
	for _, s := range probe.Streams {
		if s.CodecType != "video" {
			continue
		}
		width, height, found = s.Width, s.Height, true
		// First rotation entry wins. A stream carries at most one display matrix, which is
		// the only side-data type with a rotation field, so the list holds at most one of
		// them; stopping here says that rather than leaving a swap that would undo itself
		// if the list ever held two.
		for _, sd := range s.SideData {
			if sd.Rotation != nil {
				if isQuarterTurn(*sd.Rotation) {
					width, height = height, width
				}
				break
			}
		}
		break
	}
	if !found {
		return nil, fmt.Errorf("no video stream in %s", path)
	}
	if width <= 0 || height <= 0 {
		return nil, fmt.Errorf("invalid dimensions %dx%d in %s", width, height, path)
	}

	return &PhotoMetadata{
		Width:       width,
		Height:      height,
		Orientation: deriveOrientation(width, height),
		DateTaken:   videoDateTaken(probe.Format.Tags.AppleCreationDate, probe.Format.Tags.CreationTime),
		Duration:    parseDuration(probe.Format.Duration),
	}, nil
}

// isQuarterTurn reports whether a display-matrix rotation swaps width and height.
// ffprobe reports the angle as a float that may be negative (-90 is the common phone case).
func isQuarterTurn(deg float64) bool {
	d := math.Mod(math.Abs(deg), 180)
	return math.Abs(d-90) < 1
}

// videoDateTaken returns a video's capture time on the same clock as a photo's: the local
// wall-clock time where it was shot, labeled UTC (see parseExifDateTime). Sorting compares
// the two kinds directly, so a clip read on any other clock lands hours away from the
// photos taken beside it.
//
// The iPhone's com.apple.quicktime.creationdate holds local time with its offset, so it
// gives the wall clock exactly. Without it there is only the container's creation_time,
// which is a true UTC instant with no offset to undo; that clip stays off by its zone's
// offset (Android phones and most cameras write nothing else).
func videoDateTaken(appleCreationDate, creationTime string) time.Time {
	if t := parseAppleCreationDate(appleCreationDate); !t.IsZero() {
		return t
	}
	return parseVideoCreationTime(creationTime)
}

// parseAppleCreationDate parses com.apple.quicktime.creationdate, e.g.
// "2024-05-14T10:02:02+0200", and keeps its wall-clock fields, dropping the offset.
// Returns the zero time when absent or unparseable.
func parseAppleCreationDate(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{"2006-01-02T15:04:05-0700", time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), 0, time.UTC)
		}
	}
	return time.Time{}
}

// parseVideoCreationTime parses the container creation_time tag, an RFC 3339 UTC instant.
// It is the fallback in videoDateTaken, and is not local time. Returns the zero time when
// absent or unparseable, matching how readDateTaken treats a photo with no EXIF date.
func parseVideoCreationTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05.000000Z"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func parseDuration(s string) float64 {
	d, err := strconv.ParseFloat(s, 64)
	if err != nil || d < 0 || math.IsNaN(d) || math.IsInf(d, 0) {
		return 0
	}
	return d
}

// TranscodeVideo re-encodes a source video to a web-playable MP4, scaled to fit
// videoMaxDimension on its long edge. It mirrors ResizeImage's contract exactly (same
// skip/dry-run/force semantics, same ResizeResult) so the resize worker pool treats
// photos and videos identically.
//
// With opts.MaxMB set, a clip whose default encode comes out over the cap is encoded again
// from the source under planCappedEncode's ceiling, downscaled if the budget calls for it,
// and the result's Variant says so. A clip that fits is left exactly as the default encode
// made it. Encoding twice costs only the clips that need it, and nothing can predict a CRF
// encode's size without running it. A clip still over the cap, because it is too long to
// fit at a watchable quality or its duration is unknown, is an error and writes nothing:
// a cap is asked for because the deploy target refuses anything larger.
func TranscodeVideo(inputPath, outputPath string, opts TranscodeOptions, force, dryRun bool) (*ResizeResult, error) {
	if !force {
		if _, err := os.Stat(outputPath); err == nil {
			return &ResizeResult{Skipped: true, Message: fmt.Sprintf("exists: %s", outputPath)}, nil
		}
	}
	if dryRun {
		return &ResizeResult{DryRun: true, Message: fmt.Sprintf("DRYRUN: would write %s (video)", outputPath)}, nil
	}

	tools, err := ensureVideoTools()
	if err != nil {
		return nil, fmt.Errorf("%w\n    %s", err, VideoToolsHint())
	}
	if err := os.MkdirAll(filepath.Dir(outputPath), dirPerms); err != nil {
		return nil, fmt.Errorf("create output directory: %w", err)
	}

	// Write to a temp file in the destination directory and rename on success, so an
	// interrupted run cannot leave a truncated MP4 that the next run's os.Stat would
	// happily accept as already done.
	tmp := outputPath + ".tmp.mp4"
	defer os.Remove(tmp)

	if err := encodeVideo(tools, inputPath, tmp, defaultVideoPlan); err != nil {
		return nil, fmt.Errorf("transcode %s: %w", inputPath, err)
	}

	variant, capNote := "", ""
	if maxBytes := opts.maxBytes(); maxBytes > 0 && fileSize(tmp) > maxBytes {
		if plan, ok := planCappedEncode(maxBytes, opts.Duration); ok {
			if err := encodeVideo(tools, inputPath, tmp, plan); err != nil {
				return nil, fmt.Errorf("transcode %s under -max-video-mb %d: %w", inputPath, opts.MaxMB, err)
			}
			variant = VideoCapVariant(opts.MaxMB)
			capNote = fmt.Sprintf(", capped: %dpx at %d kbps", plan.maxDimension, plan.maxrateKbps)
		}
		if size := fileSize(tmp); size > maxBytes {
			return nil, fmt.Errorf("%s does not fit under -max-video-mb %d (%.1f MB at best, %.0fs long): "+
				"trim the clip, or raise or drop the cap", inputPath, opts.MaxMB,
				float64(size)/(1024*1024), opts.Duration)
		}
	}

	if err := os.Rename(tmp, outputPath); err != nil {
		return nil, fmt.Errorf("finalize %s: %w", outputPath, err)
	}

	msg := fmt.Sprintf("wrote: %s (video%s)", outputPath, capNote)
	if info, err := os.Stat(outputPath); err == nil {
		msg = fmt.Sprintf("wrote: %s (video, %.1f MB%s)", outputPath, float64(info.Size())/(1024*1024), capNote)
	}
	return &ResizeResult{Written: true, Message: msg, Variant: variant}, nil
}

// encodeVideo runs one ffmpeg encode of inputPath to outputPath under plan.
func encodeVideo(tools videoTools, inputPath, outputPath string, plan videoEncodePlan) error {
	args := []string{
		"-v", "error",
		"-y",
		"-i", inputPath,
		// The filter sees the frame after the display matrix has been applied, so
		// comparing iw against ih here is already the displayed orientation. -2 keeps
		// the other axis even, which yuv420p requires.
		"-vf", fmt.Sprintf("scale='if(gt(iw,ih),min(%d,iw),-2)':'if(gt(iw,ih),-2,min(%d,ih))'",
			plan.maxDimension, plan.maxDimension),
		"-c:v", "libx264",
		"-profile:v", "high",
		"-crf", videoCRF,
		"-preset", videoPreset,
	}
	if plan.maxrateKbps > 0 {
		// CRF still sets the quality wherever the ceiling leaves room, so easy stretches of
		// a capped clip are not padded out to the ceiling. One second of buffer is what
		// planCappedEncode's size bound assumes.
		rate := strconv.Itoa(plan.maxrateKbps) + "k"
		args = append(args, "-maxrate", rate, "-bufsize", rate)
	}
	args = append(args,
		"-pix_fmt", "yuv420p",
		"-c:a", "aac",
		"-b:a", videoAudioBitrate,
		"-ac", "2",
		// Drop everything except the first video and (if present) first audio stream.
		// Phone video carries timed-metadata streams that MP4 cannot hold, and '?'
		// makes the audio mapping optional so silent clips do not fail.
		"-map", "0:v:0",
		"-map", "0:a:0?",
		"-map_metadata", "-1",
		"-movflags", "+faststart",
		outputPath,
	)
	return runCommand(tools.ffmpeg, args...)
}

// fileSize returns the size of path, or 0 when it cannot be stat'd.
func fileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

// VideoOversizeWarning returns a warning string when the transcoded file exceeds the
// Cloudflare Pages per-asset limit, or "" when it is within it. Only for runs with no
// -max-video-mb: under a cap, an oversized clip fails TranscodeVideo instead.
func VideoOversizeWarning(outputPath string) string {
	size := fileSize(outputPath)
	if size <= videoSizeWarnBytes {
		return ""
	}
	limitMB := videoSizeWarnBytes / (1024 * 1024)
	return fmt.Sprintf("%s is %.1f MB, over the %d MB Cloudflare Pages per-asset limit; "+
		"it will deploy fine to S3, rsync and Surge but will be rejected by Cloudflare Pages "+
		"(-max-video-mb %d caps it)",
		filepath.Base(outputPath), float64(size)/(1024*1024), limitMB, limitMB)
}

// ExtractPoster writes a single frame from the video to outputPath as a JPEG, for use as
// the still shown in the grid and as the lightbox placeholder.
//
// The frame comes out already upright: ffmpeg applies the display matrix on decode, so a
// rotated source needs no special handling here. The JPEG is a temporary: callers hand it
// to ResizeImage so the poster goes through exactly the same WebP ladder, quality settings
// and metadata stripping as every other image in the album.
//
// offset is the timestamp in seconds, normally from PosterOffset.
func ExtractPoster(inputPath, outputPath string, offset float64) error {
	tools, err := ensureVideoTools()
	if err != nil {
		return fmt.Errorf("%w\n    %s", err, VideoToolsHint())
	}
	if err := os.MkdirAll(filepath.Dir(outputPath), dirPerms); err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}

	// -ss before -i seeks by keyframe, which is both far faster and, for the first
	// second of a clip, accurate enough for a thumbnail.
	err = runCommand(tools.ffmpeg,
		"-v", "error",
		"-y",
		"-ss", strconv.FormatFloat(offset, 'f', 3, 64),
		"-i", inputPath,
		"-frames:v", "1",
		"-q:v", "2",
		outputPath,
	)
	if err != nil {
		return fmt.Errorf("extract poster from %s: %w", inputPath, err)
	}
	return nil
}

// PosterOffset returns the timestamp to grab the poster frame from.
//
// requested is the video's {N} photogen.txt prefix (Photo.PosterOffset), nil when unset.
// It is forgiving rather than validated: a negative value becomes 0, NaN (which cannot be
// clamped) is treated as unset, and one past the end is capped posterEndMargin before it.
// With an unknown duration only the lower bound applies.
//
// Unset, it favors one second in, which skips the fade-in and autofocus hunting most clips
// open with, but falls back to the midpoint of anything shorter than two seconds so the
// seek stays inside the clip.
func PosterOffset(duration float64, requested *float64) float64 {
	if requested != nil && !math.IsNaN(*requested) {
		offset := max(*requested, 0)
		if duration > 0 {
			offset = min(offset, max(duration-posterEndMargin, 0))
		}
		return offset
	}
	if duration <= 0 {
		return 0
	}
	if half := duration / 2; half < posterMaxOffset {
		return half
	}
	return posterMaxOffset
}

// runCommand runs cmd and turns a non-zero exit into an error carrying its stderr, which
// is where ffmpeg reports the actual reason for a failure.
func runCommand(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}

// describeExecErr surfaces stderr from an *exec.ExitError, which Output() captures but
// whose Error() string omits.
func describeExecErr(err error) error {
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		if msg := strings.TrimSpace(string(exitErr.Stderr)); msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
	}
	return err
}
