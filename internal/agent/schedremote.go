package agent

import (
	"strings"

	"github.com/kevinlincg/myriagent/internal/schedules"
	"github.com/kevinlincg/myriagent/internal/syncproto"
)

func init() {
	registerRemoteExec("scheduleAction", nil, remoteScheduleAction)
	registerRemoteExec("scheduleAgent", nil, remoteScheduleAgent)
	registerRemoteExec("timedSave", nil, remoteTimed)
	registerRemoteExec("timedAction", nil, remoteTimed)
}
func remoteScheduleAction(r *syncRemote, cid string, cmd map[string]any, v *View) (string, string) {
	h := r.s.h
	h.mu.Lock()
	s := h.sched
	if s == nil || s.scan == nil || s.store == nil {
		h.mu.Unlock()
		return syncproto.CodeUnsupported, "這台的 Myriagent 沒有排程頁（或還沒讀過排程）"
	}
	task := h.findScheduleTask(str(cmd, "path"))
	if task == nil {
		h.mu.Unlock()
		return syncproto.CodeConflict, "這台找不到這個排程（可能已經刪除），請等排程頁更新"
	}
	target, name := task.Path, task.Name()
	key := strings.ToLower(target)
	if s.busy[key] {
		h.mu.Unlock()
		return syncproto.CodeBusy, "這個排程正在操作中"
	}
	s.busy[key] = true
	h.postSchedules(true)
	reader := s.reader
	h.mu.Unlock()
	var err error
	action := str(cmd, "action")
	switch action {
	case "run":
		err = reader.Run(target)
	case "stop":
		err = reader.Stop(target)
	default:
		err = reader.SetEnabled(target, action == "enable")
	}
	h.mu.Lock()
	delete(s.busy, key)
	h.requestScheduleScan()
	h.postSchedules(true)
	h.mu.Unlock()
	if err != nil {
		return syncproto.CodeConflict, "排程 " + name + "：" + err.Error()
	}
	return "", ""
}
func remoteScheduleAgent(r *syncRemote, cid string, cmd map[string]any, v *View) (string, string) {
	h := r.s.h
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.sched
	if s == nil || s.scan == nil || s.store == nil {
		return syncproto.CodeUnsupported, "這台的 Myriagent 沒有排程頁（或還沒讀過排程）"
	}
	task := h.findScheduleTask(str(cmd, "path"))
	if task == nil {
		return syncproto.CodeConflict, "這台找不到這個排程（可能已經刪除），請等排程頁更新"
	}
	work := str(cmd, "task")
	if !schedules.IsTask(work) || work == "auto" {
		return syncproto.CodeInvalid, "不認得要代理做的事"
	}
	brief := h.briefOf(*task, s.scan.Env)
	prompt := schedules.BuildPrompt(work, brief)
	note := strings.TrimSpace(str(cmd, "note"))
	if note != "" {
		prompt += "\n## 補充（其他電腦）\n\n" + note + "\n"
	}
	c := h.managementConversationOf(task.Path)
	if c != nil && c.Meta.IsDraft {
		c = nil
	}
	if c == nil {
		a := h.pickScheduleAccount(str(cmd, "accountId"))
		if a == nil {
			return syncproto.CodeConflict, "這台沒有可用的帳戶"
		}
		c = h.createConversation(a, "排程 "+task.Name()+" 的管理", brief.WorkFolder)
		schedules.Put(s.store.State.Links, task.Path, c.Meta.ID)
		s.store.Save()
	}
	h.sendHeadless(c, prompt, "（其他電腦交給代理）"+task.Path+"\n"+note)
	h.postSchedules(true)
	h.kick()
	return "", ""
}
func remoteTimed(r *syncRemote, cid string, cmd map[string]any, v *View) (string, string) {
	h := r.s.h
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.sched
	if s == nil {
		return syncproto.CodeUnsupported, "這台的 Myriagent 沒有開定時訊息（沒有排程頁）"
	}
	problem := ""
	if str(cmd, "cmd") == "timedAction" {
		problem = h.timedAction(str(cmd, "id"), str(cmd, "action"))
	} else {
		text, has := cmd["text"].(string)
		id := str(cmd, "id")
		if !has && id != "" {
			for _, t := range s.timed {
				if t.ID == id {
					text = t.Text
					break
				}
			}
		}
		wire := str(cmd, "conversation")
		local := ""
		r.s.mu.Lock()
		cfg := r.s.cfg
		own := ""
		if cfg != nil {
			own = cfg.DeviceID
		}
		r.s.mu.Unlock()
		for k := range h.convs {
			if syncproto.ServerConversationID(own, k) == wire {
				local = k
				break
			}
		}
		newConversation, _ := cmd["newConversation"].(bool)
		_, problem = h.saveTimed(id, text, str(cmd, "label"), str(cmd, "whenKind"), str(cmd, "whenValue"), local, newConversation, nil)
	}
	if problem != "" {
		code := syncproto.CodeInvalid
		if strings.HasPrefix(problem, "找不到") {
			code = syncproto.CodeConflict
		}
		return code, problem
	}
	return "", ""
}
