package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
)

// 만들 화질 목록. 원본보다 큰 높이는 건너뛴다(업스케일 방지).
type rendition struct {
	height   int
	vBitrate int // kbps
	aBitrate int // kbps
}

var renditions = []rendition{
	{480, 1200, 96},
	{720, 2400, 128},
	{1080, 3600, 192},
}

const (
	segmentSeconds  = 4    // HLS 세그먼트 길이
	keyframeSeconds = 2    // 키프레임 간격 (segmentSeconds의 약수여야 함)
	maxrateRatio    = 1.07 // 비트레이트 허용 변동폭
	bufsizeRatio    = 1.5
)

type probeInfo struct {
	width    int
	height   int
	duration float64 // 초
	hasAudio bool
}

func pickRenditions(srcHeight int) []rendition {
	var out []rendition
	for _, r := range renditions {
		if r.height <= srcHeight {
			out = append(out, r)
		}
	}
	if len(out) == 0 { // 원본이 가장 낮은 화질보다 작으면 원본 높이로 1개만
		r := renditions[0]
		r.height = srcHeight
		out = append(out, r)
	}
	return out
}

// 1080p 미만 화질에 NVENC를 쓰는 높이 기준. 1080p는 화질 우선으로 libx264.
const cpuMinHeight = 1080

// NVIDIA GPU + NVENC 사용 가능 여부를 짧은 테스트 인코딩으로 1회 확인한다.
var nvencAvailable = sync.OnceValue(func() bool {
	cmd := exec.Command(tool("ffmpeg"), "-v", "error", "-f", "lavfi", "-i", "color=s=256x256:d=0.1",
		"-c:v", "h264_nvenc", "-f", "null", "-")
	hideWindow(cmd)
	return cmd.Run() == nil
})

// 화질 1개를 인코딩하는 ffmpeg 인자. 원래 hls.sh처럼 화질마다 ffmpeg를 따로 실행한다
// (한 번에 여러 화질을 인코딩하면 NVENC 혼용 시 일부 영상의 후반부 음성이 기계음처럼 깨졌다).
// gpu가 true이고 1080p 미만이면 h264_nvenc, 아니면 libx264.
func buildArgs(input, outDir string, r rendition, hasAudio, gpu bool) []string {
	name := fmt.Sprintf("%dp", r.height)
	args := []string{"-hide_banner", "-y", "-nostats", "-progress", "pipe:1", "-i", input,
		"-map", "0:v:0", "-vf", fmt.Sprintf("scale=-2:%d", r.height),
		"-profile:v", "high",
		"-force_key_frames", fmt.Sprintf("expr:gte(t,n_forced*%d)", keyframeSeconds)}
	if gpu && r.height < cpuMinHeight {
		args = append(args, "-c:v", "h264_nvenc", "-preset", "p5", "-rc", "vbr",
			"-spatial-aq", "1", "-forced-idr", "1")
	} else {
		args = append(args, "-c:v", "libx264", "-preset", "medium", "-sc_threshold", "0")
	}
	args = append(args,
		"-b:v", fmt.Sprintf("%dk", r.vBitrate),
		"-maxrate", fmt.Sprintf("%dk", int(float64(r.vBitrate)*maxrateRatio)),
		"-bufsize", fmt.Sprintf("%dk", int(float64(r.vBitrate)*bufsizeRatio)))
	if hasAudio {
		args = append(args, "-map", "0:a:0", "-c:a", "aac", "-ar", "48000", "-b:a", fmt.Sprintf("%dk", r.aBitrate))
	}
	return append(args,
		"-f", "hls", "-hls_time", strconv.Itoa(segmentSeconds), "-hls_playlist_type", "vod",
		"-hls_flags", "independent_segments",
		"-hls_segment_filename", filepath.Join(outDir, name+"_%03d.ts"),
		filepath.Join(outDir, name+".m3u8"))
}

// 마스터 플레이리스트(playlist.m3u8) 내용. 폭은 scale=-2와 같은 방식(짝수 반올림)으로 계산한다.
func masterPlaylist(info probeInfo, rs []rendition) string {
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n")
	for _, r := range rs {
		bw := int(float64(r.vBitrate)*maxrateRatio) * 1000
		if info.hasAudio {
			bw += r.aBitrate * 1000
		}
		w := (info.width*r.height + info.height) / (2 * info.height) * 2
		fmt.Fprintf(&b, "#EXT-X-STREAM-INF:BANDWIDTH=%d,RESOLUTION=%dx%d\n%dp.m3u8\n", bw, w, r.height, r.height)
	}
	return b.String()
}

// PATH의 ffmpeg/ffprobe를 우선 쓰고, 없으면 exe와 같은 폴더에서 찾는다.
func tool(name string) string {
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	if exe, err := os.Executable(); err == nil {
		p := filepath.Join(filepath.Dir(exe), name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return name
}

func probe(ctx context.Context, input string) (probeInfo, error) {
	cmd := exec.CommandContext(ctx, tool("ffprobe"), "-v", "error",
		"-show_entries", "stream=codec_type,width,height:format=duration", "-of", "json", input)
	hideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return probeInfo{}, fmt.Errorf("ffprobe 실패: %w", err)
	}
	var res struct {
		Streams []struct {
			CodecType string `json:"codec_type"`
			Width     int    `json:"width"`
			Height    int    `json:"height"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return probeInfo{}, err
	}
	var info probeInfo
	for _, s := range res.Streams {
		switch s.CodecType {
		case "video":
			if info.height == 0 {
				info.width, info.height = s.Width, s.Height
			}
		case "audio":
			info.hasAudio = true
		}
	}
	if info.height == 0 {
		return info, fmt.Errorf("비디오 스트림이 없습니다")
	}
	info.duration, _ = strconv.ParseFloat(res.Format.Duration, 64)
	return info, nil
}

// 화질 하나의 진행 상황. frac은 0~1.
type stage struct {
	name string
	frac float64
}

// input 옆에 확장자를 뺀 이름의 폴더를 만들고 HLS로 변환한다.
// 화질마다 별도 ffmpeg를 동시에 실행한다(NVENC 화질이 x264 1080p와 겹쳐 돌아 전체 시간이 줄어든다).
// onProgress는 화질별 진행률을 받으며, 여러 고루틴에서 호출될 수 있다.
func convert(ctx context.Context, input string, onProgress func([]stage)) (string, error) {
	info, err := probe(ctx, input)
	if err != nil {
		return "", err
	}
	outDir := strings.TrimSuffix(input, filepath.Ext(input))
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return "", err
	}

	rs := pickRenditions(info.height)
	gpu := nvencAvailable()
	stages := make([]stage, len(rs))
	for i, r := range rs {
		stages[i].name = fmt.Sprintf("%dp", r.height)
	}
	ctx, cancel := context.WithCancel(ctx) // 한 화질이 실패하면 나머지도 중단
	defer cancel()
	var (
		mu       sync.Mutex
		wg       sync.WaitGroup
		firstErr error
	)
	for i, r := range rs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := runFFmpeg(ctx, buildArgs(input, outDir, r, info.hasAudio, gpu), func(t float64) {
				if info.duration <= 0 {
					return
				}
				mu.Lock()
				stages[i].frac = min(t/info.duration, 1)
				snap := append([]stage(nil), stages...)
				mu.Unlock()
				onProgress(snap)
			})
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = fmt.Errorf("%s: %w", stages[i].name, err)
				}
				mu.Unlock()
				cancel()
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return "", firstErr
	}
	if err := os.WriteFile(filepath.Join(outDir, "playlist.m3u8"), []byte(masterPlaylist(info, rs)), 0o644); err != nil {
		return "", err
	}
	return outDir, nil
}

// ffmpeg를 실행하고 -progress 출력에서 처리한 시간(초)을 onTime으로 알린다.
func runFFmpeg(ctx context.Context, args []string, onTime func(float64)) error {
	cmd := exec.CommandContext(ctx, tool("ffmpeg"), args...)
	hideWindow(cmd)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("ffmpeg 실행 실패: %w", err)
	}
	sc := bufio.NewScanner(stdout)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "out_time_us="); ok {
			if us, err := strconv.ParseFloat(v, 64); err == nil {
				onTime(us / 1e6)
			}
		}
	}
	if err := cmd.Wait(); err != nil {
		msg := stderr.String()
		if len(msg) > 500 {
			msg = msg[len(msg)-500:]
		}
		return fmt.Errorf("ffmpeg 오류: %v\n%s", err, msg)
	}
	return nil
}
