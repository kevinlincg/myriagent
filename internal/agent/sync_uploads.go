package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 網頁上傳的檔（14.3 的 E4／E6、14.19；C# 的 Hub/AgentHub.RemoteFiles.cs「addUploaded 與 BeginRemoteUploads」、Sync/RemoteFileTransfer.cs）：
//   - 遠端的 addUploaded {conversationId, uploads}：名額先算好、匯入中的計數先加上（下載期間送出被拒），背景以 E6
//     （GET /api/v1/device/blobs/{sha256}，cha_）下載到 cache/uploads/{uploadId}/，驗大小與 SHA-256，再逐一以一般附件匯入；
//     任何一個失敗整批不加，對話裡加一個 Notice 並跳 toast。匯入後的附件 id 記在 attState.uploadAttachments（網頁以上傳 id 移除，14.19）；
//     還在下載或匯入時被移除的記進 uploadRemoved，匯入完不加進輸入區、刪掉檔。
//   - 遠端的 voiceMessage {conversationId, uploads:[錄音]}：照樣下載，下載完走本機語音訊息的辨識與送出（voicemsg.go）。
//   - 伺服器草稿第一次送出的 conversationCreate 帶 uploads：先建對話（不帶第一則），上傳全部處理完再送第一則（附件和第一則一起送）；
//     沒有傳輸（同步沒連線）時什麼都不建、以 unsupported 拒絕。

func init() {
	registerRemoteExec("addUploaded", nil, func(r *syncRemote, cid string, cmd map[string]any, view *View) (string, string) {
		return r.uploadsExec(cmd, false)
	})
	registerRemoteExec("voiceMessage", nil, func(r *syncRemote, cid string, cmd map[string]any, view *View) (string, string) {
		return r.uploadsExec(cmd, true)
	})
	registerRemoteExec("conversationCreate", func(h *Hub, cmd map[string]any) syncproto.TierFacts { return syncproto.TierFacts{} },
		func(r *syncRemote, cid string, cmd map[string]any, view *View) (string, string) {
			return r.createWithUploads(cid, cmd, view)
		})
}

// remoteUploadBatches：每個對話還在下載或匯入的上傳批數，與全部處理完之後要做的事（conversationCreate 的第一則）；受 h.mu 保護
type uploadBatches struct {
	n     int
	after []func()
}

var remoteHubUploads sync.Map    // *Hub → map[string]bool；同一上傳在中樞只匯入一次
var remoteUploadBatches sync.Map // *Conv → *uploadBatches；不同中樞有不同的鎖

// convByServerID：這台的對話裡，伺服器 id 是 sid 的那一個（持有 h.mu）
func (s *syncer) convByServerID(sid string) *Conv {
	s.mu.Lock()
	dev := ""
	if s.cfg != nil {
		dev = s.cfg.DeviceID
	}
	s.mu.Unlock()
	for _, c := range s.h.convs {
		if !c.Meta.IsDraft && syncproto.ServerConversationID(dev, c.Meta.ID) == sid {
			return c
		}
	}
	return nil
}

// canTransfer：同步連著（權杖屬於連線；沒有連線就收不到網頁上傳的檔）
func (s *syncer) canTransfer() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conn != nil
}

func (r *syncRemote) uploadsExec(cmd map[string]any, voice bool) (string, string) {
	s, h := r.s, r.s.h
	claims, err := syncproto.ParseUploadClaims(cmd["uploads"])
	if err != nil || voice && len(claims) != 1 {
		return syncproto.CodeInvalid, "上傳的檔案資料不合格"
	}
	if voice && claims[0].Size > voiceMsgMaxBytes {
		return syncproto.CodeInvalid, "錄音超過 " + voiceFormatSize(voiceMsgMaxBytes)
	}
	sid, _ := cmd["conversationId"].(string)
	h.mu.Lock()
	defer h.mu.Unlock()
	defer h.kick()
	c := s.convByServerID(sid)
	if c == nil {
		return syncproto.CodeNotOwner, "這台沒有這個對話"
	}
	var onFiles func(files []uploadFile)
	if voice {
		onFiles = func(files []uploadFile) { h.remoteVoiceDownloaded(c, files[0]) }
	}
	return h.startRemoteUploads(s, c, claims, onFiles, nil)
}

// uploadFile 是一個下載好、驗過的上傳
type uploadFile struct {
	claim syncproto.UploadClaim
	path  string
	dir   string
}

// startRemoteUploads（StartRemoteUploads，持有 h.mu）：檢查傳輸與名額、先把計數加上，開始背景下載；不收回拒絕的代碼與訊息。
// onFiles 不是 nil 時下載完交給它（語音訊息），否則逐一匯入成附件；after 在這個對話的上傳全部處理完之後呼叫（持有 h.mu）
func (h *Hub) startRemoteUploads(s *syncer, c *Conv, claims []syncproto.UploadClaim, onFiles func([]uploadFile), after func()) (string, string) {
	if len(claims) == 0 {
		return syncproto.CodeInvalid, "沒有要加的上傳"
	}
	if !s.canTransfer() {
		return syncproto.CodeUnsupported, "這台電腦目前沒有和伺服器連線（或伺服器不支援媒體），收不到網頁上傳的檔案"
	}
	st := c.attState()
	activeValue, _ := remoteHubUploads.LoadOrStore(h, map[string]bool{})
	active := activeValue.(map[string]bool)
	for _, u := range claims {
		if active[u.UploadID] {
			return syncproto.CodeBusy, "這個上傳的檔案正在下載，請稍候"
		}
	}
	if onFiles == nil {
		if room := attMaxPerMessage - len(st.pending) - st.importing; len(claims) > room {
			return syncproto.CodeInvalid, fmt.Sprintf("每則訊息最多附 %d 個檔案", attMaxPerMessage)
		}
	}
	st.importing += len(claims)
	for _, u := range claims {
		st.uploadInFlight[u.UploadID] = true
		active[u.UploadID] = true
	}
	if len(claims) == 1 {
		st.importingText = "正在下載網頁上傳的「" + claims[0].Name + "」…"
	} else {
		st.importingText = fmt.Sprintf("正在下載網頁上傳的 %d 個檔案…", len(claims))
	}
	value, _ := remoteUploadBatches.LoadOrStore(c, &uploadBatches{})
	b := value.(*uploadBatches)
	b.n++
	if after != nil {
		b.after = append(b.after, after)
	}
	c.dirtyComp = true
	go h.receiveRemoteUploads(s, c, claims, onFiles)
	return "", ""
}

// finishUploadBatch（FinishRemoteUploadBatch，持有 h.mu）：一批處理完；沒有別批在處理時做延後的事（對話已不在就丟掉）
func (h *Hub) finishUploadBatch(c *Conv) {
	value, ok := remoteUploadBatches.Load(c)
	if !ok {
		return
	}
	b := value.(*uploadBatches)
	b.n--
	if b.n > 0 {
		return
	}
	remoteUploadBatches.Delete(c)
	if h.convs[c.Meta.ID] != c {
		return
	}
	for _, f := range b.after {
		f()
	}
}

// uploadCacheDir：下載中的暫存（cache/uploads）
func (h *Hub) uploadCacheDir() string { return filepath.Join(h.root, "cache", "uploads") }

// receiveRemoteUploads（背景）：逐一下載，任何一個失敗就停（已下載的也不要）
func (h *Hub) receiveRemoteUploads(s *syncer, c *Conv, claims []syncproto.UploadClaim, onFiles func([]uploadFile)) {
	files, failure := h.downloadRemoteUploads(s, claims)
	h.mu.Lock()
	defer h.mu.Unlock()
	defer h.kick()
	st := c.attState()
	st.importing -= len(claims)
	c.dirtyComp = true
	cleanup := func() {
		for _, u := range claims {
			_ = os.RemoveAll(filepath.Join(h.uploadCacheDir(), u.UploadID))
		}
	}
	clearFlight := func(id string) {
		if value, ok := remoteHubUploads.Load(h); ok {
			delete(value.(map[string]bool), id)
		}
		delete(st.uploadInFlight, id)
		delete(st.uploadRemoved, id)
	}
	if h.convs[c.Meta.ID] != c {
		for _, u := range claims {
			clearFlight(u.UploadID)
		}
		cleanup()
		h.finishUploadBatch(c)
		return
	}
	if failure != "" {
		for _, u := range claims {
			clearFlight(u.UploadID)
		}
		cleanup()
		log.Printf("對話 %s 的上傳沒有加進附件：%s", c.Meta.ID, failure)
		c.notice(h, "", "從網頁上傳的檔案沒有加進附件："+failure)
		h.toastTo(nil, "從網頁上傳的檔案沒有加進附件："+failure, "error")
		h.finishUploadBatch(c)
		return
	}
	if onFiles != nil {
		for _, u := range claims {
			clearFlight(u.UploadID)
		}
		onFiles(files)
		cleanup()
		h.finishUploadBatch(c)
		return
	}
	attDir, modelDir := h.attachmentDir(c.Meta.ID), h.modelImageDir(c.Meta.ID)
	left := len(files)
	for _, f := range files {
		f := f
		h.importAsyncDone(c, f.claim.Name, func() (*attachment, error) { return attImportFile(f.path, attDir, modelDir) },
			func(a *attachment, err error) bool {
				id := f.claim.UploadID
				removed := st.uploadRemoved[id]
				clearFlight(id)
				_ = os.RemoveAll(f.dir)
				if err == nil && !removed {
					st.uploadAttachments[id] = a.ID
				}
				if left--; left == 0 {
					// 匯入的附件在這個回呼之後才加進輸入區：延後的事（第一則）放到鎖放開之後
					go func() {
						h.mu.Lock()
						defer h.mu.Unlock()
						defer h.kick()
						h.finishUploadBatch(c)
					}()
				}
				return !removed
			})
	}
}

// downloadRemoteUploads（背景，DownloadRemoteUploadsAsync）：逐一下載到 cache/uploads/{uploadId}/{安全檔名}
func (h *Hub) downloadRemoteUploads(s *syncer, claims []syncproto.UploadClaim) ([]uploadFile, string) {
	var files []uploadFile
	cache := h.uploadCacheDir()
	if err := os.MkdirAll(cache, 0o700); err != nil {
		return nil, "建立暫存資料夾失敗：" + err.Error()
	}
	for _, u := range claims {
		dir := filepath.Join(cache, u.UploadID)
		name := syncproto.CleanFileName(u.Name)
		if name == "" || name == "." || name == ".." {
			name = "file"
		}
		path := filepath.Join(dir, name)
		if filepath.Dir(path) != dir || filepath.Dir(dir) != cache {
			return files, "「" + name + "」的檔名不合格"
		}
		_ = os.RemoveAll(dir) // 上次沒清掉的暫存
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return files, "「" + name + "」下載失敗：" + err.Error()
		}
		if err := s.downloadUpload(u, path); err != nil {
			var bad *badUploadError
			if errors.As(err, &bad) {
				return files, "「" + name + "」下載後的內容和上傳的不一樣（" + bad.msg + "）"
			}
			return files, "「" + name + "」下載失敗：" + err.Error()
		}
		files = append(files, uploadFile{claim: u, path: path, dir: dir})
	}
	return files, ""
}

type badUploadError struct{ msg string }

func (e *badUploadError) Error() string { return e.msg }

// downloadUpload（RemoteFileTransfer.DownloadUploadAsync）：E6 下載，邊收邊算 SHA-256、計長度，大小與雜湊都對才留下檔案
func (s *syncer) downloadUpload(u syncproto.UploadClaim, dest string) (err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	defer cancel()
	resp, err := s.deviceDo(ctx, func(origin string) (*http.Request, error) {
		return http.NewRequest(http.MethodGet, origin+"/api/v1/device/blobs/"+u.Sha256, nil)
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return &badUploadError{"伺服器上找不到這個上傳的檔（可能已經過期）"}
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("伺服器回 %d", resp.StatusCode)
	case resp.ContentLength >= 0 && resp.ContentLength != u.Size:
		return &badUploadError{fmt.Sprintf("伺服器的檔案大小（%d）和上傳時的（%d）不一樣", resp.ContentLength, u.Size)}
	}
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		_ = f.Close()
		if !ok {
			_ = os.Remove(dest)
		}
	}()
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, hash), io.LimitReader(resp.Body, u.Size+1))
	if err != nil {
		return err
	}
	if n > u.Size {
		return &badUploadError{"下載的內容比上傳的檔大"}
	}
	if n != u.Size {
		return &badUploadError{fmt.Sprintf("下載的內容（%d 位元組）比上傳的檔（%d 位元組）小", n, u.Size)}
	}
	if hex.EncodeToString(hash.Sum(nil)) != u.Sha256 {
		return &badUploadError{"下載的內容和上傳時的 SHA-256 不一樣"}
	}
	if err := f.Close(); err != nil {
		return err
	}
	ok = true
	return nil
}

// remoteVoiceDownloaded（持有 h.mu）：遠端的語音訊息下載好了：照本機的語音訊息辨識、送出（提示給這台的視窗）
func (h *Hub) remoteVoiceDownloaded(c *Conv, f uploadFile) {
	data, err := os.ReadFile(f.path)
	if err != nil || len(data) == 0 || len(data) > voiceMsgMaxBytes {
		h.toastTo(nil, "遠端的語音訊息讀不了", "error")
		return
	}
	ext := strings.ToLower(filepath.Ext(f.claim.Name))
	switch ext {
	case ".weba", ".m4a", ".ogg", ".wav":
	case ".webm":
		ext = ".weba"
	default:
		ext = ".weba"
	}
	transcriber := h.voiceTranscriber()
	dir, modelDir := h.attachmentDir(c.Meta.ID), h.modelImageDir(c.Meta.ID)
	voiceBusy[c]++
	h.postVoiceComposer(c)
	go h.voiceTranscribeAndSend(remoteDiscardView(), c, transcriber, dir, modelDir, voiceRecordingName(time.Now(), ext), data, "")
}

// createWithUploads：conversationCreate（帶 uploads 時先建對話、上傳處理完再送第一則）
func (r *syncRemote) createWithUploads(cid string, cmd map[string]any, view *View) (string, string) {
	raw, has := cmd["uploads"]
	if !has || raw == nil {
		return r.create(cid, cmd, view)
	}
	s, h := r.s, r.s.h
	claims, err := syncproto.ParseUploadClaims(raw)
	if err != nil {
		return syncproto.CodeInvalid, "上傳的檔案資料不合格"
	}
	if !s.canTransfer() {
		return syncproto.CodeUnsupported, "這台電腦目前沒有和伺服器連線（或伺服器不支援媒體），收不到網頁上傳的檔案"
	}
	if len(claims) > attMaxPerMessage {
		return syncproto.CodeInvalid, fmt.Sprintf("每則訊息最多附 %d 個檔案", attMaxPerMessage)
	}
	text, _ := cmd["text"].(string)
	_, hasTitle := cmd["title"].(string)
	first := map[string]any{}
	for k, v := range cmd {
		if k != "text" && k != "uploads" {
			first[k] = v
		}
	}
	if code, msg := r.create(cid, first, view); code != "" {
		return code, msg
	}
	local, _ := syncproto.LocalIDForCreated(cid)
	h.mu.Lock()
	defer h.mu.Unlock()
	defer h.kick()
	c := h.convs[local]
	if c == nil {
		return "", ""
	}
	sendFirst := func() {
		if strings.TrimSpace(text) == "" && !c.hasPendingAttachments() {
			return
		}
		if !hasTitle && strings.TrimSpace(text) != "" {
			c.Meta.Title = titleFrom(text)
			c.changed()
		}
		h.send(remoteDiscardView(), c, text)
	}
	if code, msg := h.startRemoteUploads(s, c, claims, nil, sendFirst); code != "" {
		// 對話已經建好：第一則照送（上傳沒收到的原因寫進對話）
		c.notice(h, "", "從網頁上傳的檔案沒有加進附件："+msg)
		sendFirst()
	}
	return "", ""
}

// remoteDiscardView：遠端指令執行完之後才做的事用的檢視（輸出已經回給伺服器，這裡的訊息丟掉）
func remoteDiscardView() *View {
	return &View{id: -1, out: make(chan []byte, 64), mode: "remote", open: map[string]bool{}, visible: map[string]bool{}}
}

// 遠端送出只取網頁上傳的待送附件，不能送走本機使用者尚未送出的檔案。
func (c *Conv) hasAttachmentsFor(v *View) bool {
	if v == nil || v.mode != "remote" {
		return c.hasPendingAttachments()
	}
	if c.att == nil {
		return false
	}
	for _, a := range c.att.pending {
		for _, id := range c.att.uploadAttachments {
			if a.ID == id {
				return true
			}
		}
	}
	return false
}
func (c *Conv) takeAttachmentsFor(v *View) []*attachment {
	if v == nil || v.mode != "remote" {
		list := c.takePendingAttachments()
		if c.att != nil {
			for key, id := range c.att.uploadAttachments {
				for _, a := range list {
					if a.ID == id {
						delete(c.att.uploadAttachments, key)
						break
					}
				}
			}
		}
		return list
	}
	if c.att == nil {
		return nil
	}
	wanted := map[string]bool{}
	for _, id := range c.att.uploadAttachments {
		wanted[id] = true
	}
	list := []*attachment{}
	left := []*attachment{}
	for _, a := range c.att.pending {
		if wanted[a.ID] {
			list = append(list, a)
		} else {
			left = append(left, a)
		}
	}
	c.att.pending = left
	for key, id := range c.att.uploadAttachments {
		if wanted[id] {
			delete(c.att.uploadAttachments, key)
		}
	}
	if len(list) > 0 {
		c.dirtyComp = true
	}
	return list
}
