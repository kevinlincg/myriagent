package hubserver

import (
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 帶上傳的瀏覽器指令（14.3「addUploaded 的 size」、14.19）：addUploaded、voiceMessage、removeAttachment 與草稿的 conversationCreate.uploads。
//   - 伺服器簽信封之前以 tryVerify 確認每一筆上傳都是這台伺服器上完成、沒過期的，不符立即以 invalid 拒絕（不簽、不送）。
//   - 伺服器草稿上的 addUploaded／removeAttachment 不轉給電腦（草稿還沒有電腦上的對話），記在草稿上；第一次送出的 conversationCreate 帶 uploads。
//   - removeAttachment：那台沒宣告 att1 時立即拒絕 unsupported（舊版找不到這個 id 會回 done 卻沒移除）。

const uploadsMissingText = "上傳的檔案在伺服器上找不到、內容對不上或已過期，請重新上傳"

func init() {
	registerBrowserCmd("addUploaded", func(g *gateway, bc *browserConn, cid string, cmd map[string]any) cmdResult {
		return g.uploadsCmd(bc, cid, cmd)
	})
	registerBrowserCmd("voiceMessage", func(g *gateway, bc *browserConn, cid string, cmd map[string]any) cmdResult {
		return g.uploadsCmd(bc, cid, cmd)
	})
	registerBrowserCmd("removeAttachment", func(g *gateway, bc *browserConn, cid string, cmd map[string]any) cmdResult {
		if cid == "" {
			return cmdResult{Error: "invalid"}
		}
		id, _ := cmd["conversationId"].(string)
		att, _ := cmd["id"].(string)
		if isDraftID(id) {
			d := g.drafts[id]
			if d == nil || d.session != bc.session {
				g.sendDraftClosed(bc, id)
				return cmdResult{Error: "invalid"}
			}
			m := mediaOf(g.s)
			list := m.draftUploads[id]
			for i, u := range list {
				if u.UploadID == att {
					m.draftUploads[id] = append(list[:i:i], list[i+1:]...)
					break
				}
			}
			g.resultTo(bc, cid, "done", "", "", nil)
			return cmdResult{Accepted: true}
		}
		if c := g.convs[id]; c != nil {
			if d := g.devices[c.deviceID]; d != nil && d.conn != nil && !hasFeature(d.conn, syncproto.FeatureAtt) {
				g.resultTo(bc, cid, "rejected", syncproto.CodeUnsupported, "版本太舊，還不能移除已附加的檔案；請先更新那台", nil)
				return cmdResult{Accepted: true}
			}
		}
		return g.forward(bc, cid, cmd)
	})
	draftCreateHooks = append(draftCreateHooks, func(g *gateway, d *draft, cmd map[string]any) (string, string) {
		list := mediaOf(g.s).draftUploads[d.id]
		if len(list) == 0 {
			return "", ""
		}
		if !mediaOf(g.s).uploads.tryVerify(list) {
			return syncproto.CodeInvalid, uploadsMissingText
		}
		cmd["uploads"] = claimsJSON(list)
		return "", ""
	})
}

func hasFeature(c *deviceConn, f string) bool {
	if c == nil || c.hello == nil {
		return false
	}
	for _, x := range c.hello.Features {
		if x == f {
			return true
		}
	}
	return false
}

func claimsJSON(list []syncproto.UploadClaim) []any {
	out := make([]any, 0, len(list))
	for _, u := range list {
		out = append(out, map[string]any{"uploadId": u.UploadID, "name": u.Name, "size": float64(u.Size), "sha256": u.Sha256})
	}
	return out
}

// uploadsCmd：addUploaded／voiceMessage（持有 g.mu）
func (g *gateway) uploadsCmd(bc *browserConn, cid string, cmd map[string]any) cmdResult {
	if cid == "" {
		return cmdResult{Error: "invalid"}
	}
	name, _ := cmd["cmd"].(string)
	claims, err := syncproto.ParseUploadClaims(cmd["uploads"])
	if err != nil || name == "voiceMessage" && len(claims) != 1 {
		return cmdResult{Error: "invalid"}
	}
	m := mediaOf(g.s)
	if !m.uploads.tryVerify(claims) {
		g.resultTo(bc, cid, "rejected", syncproto.CodeInvalid, uploadsMissingText, nil)
		return cmdResult{Accepted: true}
	}
	id, _ := cmd["conversationId"].(string)
	if !isDraftID(id) {
		return g.forward(bc, cid, cmd)
	}
	d := g.drafts[id]
	if d == nil || d.session != bc.session {
		g.sendDraftClosed(bc, id)
		return cmdResult{Error: "invalid"}
	}
	if name != "addUploaded" {
		// 語音訊息要先有電腦上的對話（錄音辨識在那台）：草稿上不收
		g.resultTo(bc, cid, "rejected", syncproto.CodeInvalid, "新對話請先送出一則文字訊息，再錄語音訊息", nil)
		return cmdResult{Accepted: true}
	}
	list := m.draftUploads[id]
	for _, c := range claims {
		dup := false
		for _, x := range list {
			dup = dup || x.UploadID == c.UploadID
		}
		if !dup {
			list = append(list, c)
		}
	}
	if len(list) > syncproto.MaxUploadClaims {
		g.resultTo(bc, cid, "rejected", syncproto.CodeInvalid, "每則訊息最多附 20 個檔案", nil)
		return cmdResult{Accepted: true}
	}
	m.draftUploads[id] = list
	d.used = time.Now()
	g.resultTo(bc, cid, "done", "", "", nil)
	return cmdResult{Accepted: true}
}
