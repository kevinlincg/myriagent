package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// 把使用者選的檔案（或貼上的圖片）複製進對話的附件資料夾，並準備給模型看的圖（C# 的 AgentAttachmentProcessor）：
// 圖片見 attachimage.go；影片以 ffmpeg 均勻擷取畫面；文件只複製。

const (
	attFrameTimeout   = 30 * time.Second // 擷取單張影片畫面的逾時（壞檔可能讓 ffmpeg 卡住）
	attProbeTimeout   = 20 * time.Second
	attMaxCreateTries = 100 // 建立存檔時遇到同名檔最多重新挑幾次名字
)

func newAttachmentID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// attImportFile：複製一個本機檔案進附件資料夾
func attImportFile(src, attDir, modelDir string) (*attachment, error) {
	info, err := os.Stat(src)
	if err != nil || info.IsDir() {
		return nil, fmt.Errorf("找不到檔案：%s", src)
	}
	if info.Size() > attMaxBytes {
		return nil, fmt.Errorf("「%s」超過 %s，請改把檔案放在工作資料夾，在訊息中告訴代理路徑", info.Name(), attFormatSize(attMaxBytes))
	}
	if err := os.MkdirAll(attDir, 0o755); err != nil {
		return nil, err
	}
	a := &attachment{ID: newAttachmentID(), FileName: info.Name(), Kind: attClassify(info.Name()), SizeBytes: info.Size()}
	in, err := os.Open(src)
	if err != nil {
		return nil, err
	}
	defer in.Close()
	out, err := attCreateStoredFile(attDir, info.Name())
	if err != nil {
		return nil, err
	}
	a.StoredPath = out.Name()
	_, err = io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		attDeletePartial(a, modelDir)
		return nil, err
	}
	attPrepare(a, modelDir)
	return a, nil
}

// attImportBytes：網頁送來的檔案內容。imageOnly＝剪貼簿貼上的圖片（種類固定是圖片）；否則種類照檔名（語音訊息的錄音）
func attImportBytes(data []byte, fileName, attDir, modelDir string, imageOnly bool) (*attachment, error) {
	if err := os.MkdirAll(attDir, 0o755); err != nil {
		return nil, err
	}
	a := &attachment{ID: newAttachmentID(), Kind: attKindImage, SizeBytes: int64(len(data))}
	if !imageOnly {
		a.Kind = attClassify(fileName)
	}
	out, err := attCreateStoredFile(attDir, fileName)
	if err != nil {
		return nil, err
	}
	a.StoredPath = out.Name()
	a.FileName = filepath.Base(out.Name())
	_, err = out.Write(data)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		attDeletePartial(a, modelDir)
		return nil, err
	}
	attPrepare(a, modelDir)
	return a, nil
}

// attCreateStoredFile：在附件資料夾建立新檔（O_EXCL，絕不覆寫別的附件）。同一批附件是平行匯入的：
// 同名檔可能在挑名字時還不存在、建立前卻被另一個匯入搶先，這時重新挑名字（會看到它而改用「名稱 (2)」）
func attCreateStoredFile(dir, fileName string) (*os.File, error) {
	for attempt := 1; ; attempt++ {
		p := filepath.Join(dir, attMakeStoredFileName(fileName, func(n string) bool {
			_, err := os.Lstat(filepath.Join(dir, n))
			return err == nil
		}))
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, os.ErrExist) || attempt >= attMaxCreateTries {
			return nil, err
		}
	}
}

// attDeletePartial：匯入到一半失敗：刪掉這次建立的複本與給模型看的圖，不留下不屬於任何附件的殘檔。
// StoredPath 要等這次匯入建好檔案才設定，建檔前就失敗時不會刪到同名的別的附件；給模型的圖都以附件 Id 命名
func attDeletePartial(a *attachment, modelDir string) {
	if a.StoredPath == "" {
		return
	}
	files := append([]string{a.StoredPath}, a.ModelImagePaths...)
	if m, err := filepath.Glob(filepath.Join(modelDir, a.ID+"*")); err == nil {
		files = append(files, m...)
	}
	for _, p := range files {
		if p != "" {
			_ = os.Remove(p)
		}
	}
}

func attPrepare(a *attachment, modelDir string) {
	switch a.Kind {
	case attKindImage:
		attPrepareImage(a, modelDir)
	case attKindVideo:
		attPrepareVideo(a, modelDir)
	}
}

// attTool：找 ffmpeg／ffprobe（PATH 與常見的安裝位置）；找不到回空字串
var attTool = func(name string) string {
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	for _, dir := range []string{"/opt/homebrew/bin", "/usr/local/bin"} {
		p := filepath.Join(dir, name)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p
		}
	}
	return ""
}

func attRun(timeout time.Duration, name string, args ...string) (int, []byte) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode(), out
		}
		return -1, out
	}
	return 0, out
}

// attProbeDuration：影片長度（秒）；讀不到回 0
func attProbeDuration(p string) float64 {
	ffprobe := attTool("ffprobe")
	if ffprobe == "" {
		return 0
	}
	code, out := attRun(attProbeTimeout, ffprobe, "-v", "error", "-show_entries", "format=duration", "-of", "json", p)
	if code != 0 {
		return 0
	}
	var r struct {
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if json.Unmarshal(out, &r) != nil {
		return 0
	}
	d, err := strconv.ParseFloat(strings.TrimSpace(r.Format.Duration), 64)
	if err != nil || d < 0 {
		return 0
	}
	return d
}

// attExtractFrameArgs：擷取單張畫面的參數。縮放濾鏡套在 ffmpeg 依旋轉中繼資料轉正之後，以 min(上限, 原尺寸)＋force_original_aspect_ratio=decrease
// 只限制長邊、不放大（手機直拍是編碼 1920×1080＋旋轉 90°，依編碼寬度決定縮放會把轉正後 1080 的寬放大）；
// -update 1 讓 image2 把輸出路徑當成單一檔名，路徑裡的「%d」不會被當成序號樣式代換
func attExtractFrameArgs(p string, seconds float64, target string, maxEdge int) []string {
	edge := strconv.Itoa(maxEdge)
	return []string{
		"-hide_banner", "-loglevel", "error", "-y",
		"-ss", strconv.FormatFloat(seconds, 'f', -1, 64),
		"-i", p, "-frames:v", "1", "-q:v", "3",
		"-vf", "scale='min(" + edge + ",iw)':'min(" + edge + ",ih)':force_original_aspect_ratio=decrease",
		"-update", "1",
		target,
	}
}

func attExtractFrame(p string, seconds float64, target string, maxEdge int) bool {
	ffmpeg := attTool("ffmpeg")
	if ffmpeg == "" {
		return false
	}
	code, _ := attRun(attFrameTimeout, ffmpeg, attExtractFrameArgs(p, seconds, target, maxEdge)...)
	fi, err := os.Stat(target)
	return code == 0 && err == nil && fi.Size() > 0
}

// attPrepareVideo：影片兩種代理都看不了，改附均勻擷取的畫面；沒有 ffmpeg 或擷取失敗就沒有畫面（說明文字會寫「無法擷取畫面」）
func attPrepareVideo(a *attachment, modelDir string) {
	a.DurationSeconds = attProbeDuration(a.StoredPath)
	if err := os.MkdirAll(modelDir, 0o755); err != nil {
		return
	}
	secs := attFrameSeconds(a.DurationSeconds, attVideoFrameCount)
	for i, s := range secs {
		target := filepath.Join(modelDir, fmt.Sprintf("%s_%d.jpg", a.ID, i+1))
		if attExtractFrame(a.StoredPath, s, target, attVideoFrameEdge) {
			a.ModelImagePaths = append(a.ModelImagePaths, target)
			a.FrameSeconds = append(a.FrameSeconds, s)
		}
	}
}
