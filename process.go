/*
Copyright (C) 2026 Paolo Galeone <nessuno@nerdz.eu>

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as published by
the Free Software Foundation, either version 3 of the License, or
(at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program.  If not, see <http://www.gnu.org/licenses/>.
*/

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// The processing runs the command-line tools, vips and ffmpeg, each file in a process of its
// own: what an upload does to a decoder stays there, and a timeout ends it. The files are
// read by their content, never by their name or Content-Type, and only these formats:
// JPEG, PNG, GIF, WebP and HEIF/AVIF images; MP4/MOV, Matroska/WebM and AVI videos.

// Source is what the first bytes of an upload say it is.
type Source struct {
	Kind     string
	Loader   string // images: the vips loader that must read it
	Lossless bool   // images: stored lossless (PNG, GIF, lossless WebP)
	Animated bool   // images: may have frames (GIF, WebP)
}

var heifBrands = map[string]bool{
	"heic": true, "heix": true, "heim": true, "heis": true, "hevc": true, "hevx": true,
	"mif1": true, "msf1": true, "avif": true, "avis": true,
}

// Sniff returns what head, the first bytes of a file (512 are enough), is.
func Sniff(head []byte) (Source, bool) {
	switch {
	case bytes.HasPrefix(head, []byte{0xFF, 0xD8, 0xFF}):
		return Source{Kind: KindImage, Loader: "jpegload"}, true
	case bytes.HasPrefix(head, []byte("\x89PNG\r\n\x1a\n")):
		return Source{Kind: KindImage, Loader: "pngload", Lossless: true}, true
	case bytes.HasPrefix(head, []byte("GIF87a")), bytes.HasPrefix(head, []byte("GIF89a")):
		return Source{Kind: KindImage, Loader: "gifload", Lossless: true, Animated: true}, true
	case len(head) >= 16 && string(head[0:4]) == "RIFF" && string(head[8:12]) == "WEBP":
		// lossless: the first bitstream is VP8L, not "VP8 " (an extended file starts with a
		// VP8X header, then the alpha, the frames)
		lossy, ll := bytes.Index(head[12:], []byte("VP8 ")), bytes.Index(head[12:], []byte("VP8L"))
		lossless := ll >= 0 && (lossy < 0 || ll < lossy)
		return Source{Kind: KindImage, Loader: "webpload", Lossless: lossless, Animated: true}, true
	case len(head) >= 12 && string(head[0:4]) == "RIFF" && string(head[8:12]) == "AVI ":
		return Source{Kind: KindVideo}, true
	case bytes.HasPrefix(head, []byte{0x1A, 0x45, 0xDF, 0xA3}): // EBML: Matroska, WebM
		return Source{Kind: KindVideo}, true
	case len(head) >= 12 && string(head[4:8]) == "ftyp": // ISO base media: MP4, MOV, HEIF
		if heifBrands[string(head[8:12])] {
			return Source{Kind: KindImage, Loader: "heifload"}, true
		}
		return Source{Kind: KindVideo}, true
	}
	return Source{}, false
}

// UserError is an error the user caused, and reads: Status is the HTTP status.
type UserError struct {
	Status int
	Msg    string
}

func (e *UserError) Error() string { return e.Msg }

func userErr(status int, format string, a ...any) error {
	return &UserError{Status: status, Msg: fmt.Sprintf(format, a...)}
}

// Output is the processed file, ready for the bucket.
type Output struct {
	Main, Poster, Thumb string // paths; Poster only for a video
	Width, Height       int
	Duration            float64
}

// Size is the bytes of the output files.
func (o *Output) Size() int64 {
	var n int64
	for _, p := range []string{o.Main, o.Poster, o.Thumb} {
		if p == "" {
			continue
		}
		if fi, err := os.Stat(p); err == nil {
			n += fi.Size()
		}
	}
	return n
}

// Processor converts the uploads.
type Processor struct {
	cfg *Config
}

// run runs a command: its standard output, or an error with the end of its standard error.
func run(ctx context.Context, timeout time.Duration, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return nil, fmt.Errorf("%s: %w", name, ctx.Err())
	}
	if err != nil {
		msg := stderr.Bytes()
		if len(msg) > 2048 {
			msg = msg[len(msg)-2048:]
		}
		return nil, fmt.Errorf("%s: %w: %s", name, err, bytes.TrimSpace(msg))
	}
	return stdout.Bytes(), nil
}

// imageInfo is what vipsheader says of an image.
type imageInfo struct {
	Width, Height, Pages int
	Loader               string
}

func (p *Processor) imageHeader(ctx context.Context, path string) (*imageInfo, error) {
	out, err := run(ctx, 30*time.Second, "vipsheader", "-a", path)
	if err != nil {
		return nil, err
	}
	info := imageInfo{Pages: 1}
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), ": ")
		if !ok {
			continue
		}
		switch k {
		case "width":
			info.Width, _ = strconv.Atoi(v)
		case "height":
			info.Height, _ = strconv.Atoi(v)
		case "n-pages":
			info.Pages, _ = strconv.Atoi(v)
		case "vips-loader":
			info.Loader = v
		}
	}
	if info.Width <= 0 || info.Height <= 0 {
		return nil, errors.New("vipsheader: no size")
	}
	return &info, nil
}

// ProbeImage checks the image at path before it is converted: it is what it looks like, and
// its pixels are within the limits.
func (p *Processor) ProbeImage(ctx context.Context, path string, src Source) (*imageInfo, error) {
	info, err := p.imageHeader(ctx, path)
	if err != nil {
		return nil, userErr(422, "the file is not an image that can be read")
	}
	if info.Loader != src.Loader {
		return nil, userErr(422, "the file is not an image that can be read")
	}
	pixels := int64(info.Width) * int64(info.Height)
	if pixels > p.cfg.MaxImagePixels {
		return nil, userErr(413, "the image is too large: at most %d megapixels", p.cfg.MaxImagePixels/1_000_000)
	}
	if src.Animated && info.Pages > 1 {
		if info.Pages > p.cfg.MaxImageFrames {
			return nil, userErr(413, "the animation has too many frames: at most %d", p.cfg.MaxImageFrames)
		}
		if pixels*int64(info.Pages) > 4*p.cfg.MaxImagePixels {
			return nil, userErr(413, "the animation is too large")
		}
	}
	return info, nil
}

// webp returns the output file name of vips for a WebP, with its options: no metadata at all
// (keep=none: no EXIF, no XMP, no ICC profile, the pixels are converted to sRGB before).
func webp(path string, lossless bool, quality int) string {
	if lossless {
		return path + "[lossless,keep=none,effort=4]"
	}
	return fmt.Sprintf("%s[Q=%d,keep=none,effort=4]", path, quality)
}

// thumbnail runs vips thumbnail: in fits a side × side square (only shrinking), turned upright
// as its orientation says, in sRGB, saved as out (a webp name).
func thumbnail(ctx context.Context, in, out string, side int) error {
	s := strconv.Itoa(side)
	_, err := run(ctx, 2*time.Minute, "vips", "thumbnail", in, out, s, "--height", s, "--size", "down", "--output-profile", "srgb")
	return err
}

// Image converts the image at path, checked by ProbeImage, into dir: the WebP and its
// thumbnail. A lossless source stays lossless; a photo is saved at ImageQuality.
func (p *Processor) Image(ctx context.Context, path string, src Source, info *imageInfo, dir string) (*Output, error) {
	in := path
	if src.Animated && info.Pages > 1 {
		in += "[n=-1]" // every frame
	}
	o := &Output{Main: filepath.Join(dir, "main.webp"), Thumb: filepath.Join(dir, "thumb.webp")}
	if err := thumbnail(ctx, in, webp(o.Main, src.Lossless, p.cfg.ImageQuality), p.cfg.MaxImageSide); err != nil {
		return nil, err
	}
	// the thumbnail of an animation is its first frame
	if err := thumbnail(ctx, o.Main, webp(o.Thumb, false, 80), p.cfg.ThumbSide); err != nil {
		return nil, err
	}
	out, err := p.imageHeader(ctx, o.Main)
	if err != nil {
		return nil, err
	}
	o.Width, o.Height = out.Width, out.Height
	return o, nil
}

// The inputs ffmpeg reads: only local files, of the formats Sniff lets through.
var ffInput = []string{"-protocol_whitelist", "file", "-format_whitelist", "mov,matroska,avi"}

// videoInfo is what ffprobe says of a video.
type videoInfo struct {
	Width, Height int
	Duration      float64 // 0: unknown (a WebM recorded by a browser has none)
	HasAudio      bool
	Transfer      string // the transfer of the colours: smpte2084 (PQ) or arib-std-b67 (HLG) are HDR
	Primaries     string
	Matrix        string
}

type ffprobeOut struct {
	Streams []struct {
		CodecType   string `json:"codec_type"`
		Width       int    `json:"width"`
		Height      int    `json:"height"`
		Transfer    string `json:"color_transfer"`
		Primaries   string `json:"color_primaries"`
		Space       string `json:"color_space"`
		Disposition struct {
			AttachedPic int `json:"attached_pic"`
		} `json:"disposition"`
	} `json:"streams"`
	Format struct {
		Duration string `json:"duration"`
	} `json:"format"`
}

func (p *Processor) probe(ctx context.Context, path string) (*videoInfo, error) {
	args := append([]string{"-v", "error"}, ffInput...)
	args = append(args, "-print_format", "json", "-show_format", "-show_streams", "-i", path)
	out, err := run(ctx, time.Minute, "ffprobe", args...)
	if err != nil {
		return nil, err
	}
	var pr ffprobeOut
	if err := json.Unmarshal(out, &pr); err != nil {
		return nil, err
	}
	var info videoInfo
	video := false
	for _, s := range pr.Streams {
		switch {
		case s.CodecType == "video" && s.Disposition.AttachedPic == 0 && !video:
			video = true
			info.Width, info.Height = s.Width, s.Height
			info.Transfer, info.Primaries, info.Matrix = s.Transfer, s.Primaries, s.Space
		case s.CodecType == "audio":
			info.HasAudio = true
		}
	}
	if !video {
		return nil, errors.New("no video stream")
	}
	if d, err := strconv.ParseFloat(pr.Format.Duration, 64); err == nil && !math.IsNaN(d) && d > 0 {
		info.Duration = d
	}
	return &info, nil
}

// ProbeVideo checks the video at path before it is queued.
func (p *Processor) ProbeVideo(ctx context.Context, path string) (*videoInfo, error) {
	info, err := p.probe(ctx, path)
	if err != nil {
		return nil, userErr(422, "the file is not a video that can be read")
	}
	if info.Width <= 0 || info.Height <= 0 || info.Width > 8192 || info.Height > 8192 {
		return nil, userErr(422, "the video is too large: at most 8192 pixels a side")
	}
	if info.Duration > float64(p.cfg.MaxVideoSecs)+0.5 {
		return nil, userErr(413, "the video is too long: at most %d seconds", p.cfg.MaxVideoSecs)
	}
	return info, nil
}

// the names zscale knows, of the colours of the HDR videos: what ffprobe says goes in the
// filter only when it is one of these
var (
	hdrTransfers = map[string]bool{"smpte2084": true, "arib-std-b67": true}
	zPrimaries   = map[string]bool{"bt2020": true, "bt709": true, "smpte432": true, "smpte431": true}
	zMatrices    = map[string]bool{"bt2020nc": true, "bt2020c": true, "bt709": true}
)

// videoFilter is the filter of the encode: at most side × side, even sizes, and HDR
// tone-mapped to SDR (bt709): the browsers and the phones show 8-bit VP9 everywhere, and
// HDR shown as SDR without the tone mapping looks washed out.
func videoFilter(info *videoInfo, side int) string {
	s := strconv.Itoa(side)
	f := "scale=w='min(iw," + s + ")':h='min(ih," + s + ")':force_original_aspect_ratio=decrease:force_divisible_by=2"
	if hdrTransfers[info.Transfer] {
		prim, matrix := "bt2020", "bt2020nc"
		if zPrimaries[info.Primaries] {
			prim = info.Primaries
		}
		if zMatrices[info.Matrix] {
			matrix = info.Matrix
		}
		f += ",zscale=tin=" + info.Transfer + ":pin=" + prim + ":min=" + matrix + ":t=linear:npl=100," +
			"format=gbrpf32le,zscale=p=bt709,tonemap=tonemap=hable:desat=0,zscale=t=bt709:m=bt709:r=tv"
	}
	return f + ",format=yuv420p"
}

// Video encodes the video at path, checked by ProbeVideo, into dir: VP9 and Opus in WebM, at
// most MaxVideoSide and MaxVideoSecs, without any metadata (no location, no dates, no
// chapters, no subtitles); then a frame of it as its poster and thumbnail.
func (p *Processor) Video(ctx context.Context, path string, info *videoInfo, dir string) (*Output, error) {
	o := &Output{
		Main:   filepath.Join(dir, "main.webm"),
		Poster: filepath.Join(dir, "poster.webp"),
		Thumb:  filepath.Join(dir, "thumb.webp"),
	}
	secs := strconv.Itoa(p.cfg.MaxVideoSecs)
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-y", "-threads", strconv.Itoa(p.cfg.VideoThreads)}
	args = append(args, ffInput...)
	args = append(args, "-i", path,
		"-t", secs,
		"-map", "0:v:0", "-map", "0:a:0?", "-sn", "-dn",
		"-map_metadata", "-1", "-map_metadata:s", "-1", "-map_chapters", "-1",
		"-vf", videoFilter(info, p.cfg.MaxVideoSide), "-fpsmax", "60",
		"-c:v", "libvpx-vp9", "-crf", strconv.Itoa(p.cfg.VideoCRF), "-b:v", "0",
		"-deadline", "good", "-cpu-used", "4", "-row-mt", "1", "-tile-columns", "2", "-g", "240",
		"-colorspace", "bt709", "-color_primaries", "bt709", "-color_trc", "bt709", "-color_range", "tv",
		"-c:a", "libopus", "-b:a", "96k", "-ac", "2", "-ar", "48000",
		"-fflags", "+bitexact", "-flags:v", "+bitexact", "-flags:a", "+bitexact",
		"-cues_to_front", "1", "-f", "webm", o.Main)
	// VP9 runs at about real time on 4 threads, HDR at half of it: 20× the length is plenty
	timeout := time.Duration(p.cfg.MaxVideoSecs)*20*time.Second + time.Minute
	if _, err := run(ctx, timeout, "ffmpeg", args...); err != nil {
		return nil, err
	}

	out, err := p.probe(ctx, o.Main)
	if err != nil {
		return nil, err
	}
	o.Width, o.Height, o.Duration = out.Width, out.Height, out.Duration

	// the poster: the frame at a third of the video, at most at 1 s (the first is often black)
	frame := filepath.Join(dir, "frame.png")
	at := math.Min(1, o.Duration/3)
	if _, err := run(ctx, time.Minute, "ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error", "-y",
		"-ss", strconv.FormatFloat(at, 'f', 3, 64), "-i", o.Main, "-frames:v", "1", "-update", "1", frame); err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(frame) }()
	if err := thumbnail(ctx, frame, webp(o.Poster, false, 85), p.cfg.MaxVideoSide); err != nil {
		return nil, err
	}
	if err := thumbnail(ctx, frame, webp(o.Thumb, false, 80), p.cfg.ThumbSide); err != nil {
		return nil, err
	}
	return o, nil
}
