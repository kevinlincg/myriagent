package agent

// 本機狀態面板只讀已收到的 CLI 回報；開面板不啟動程序、不續接持續目標。
func (h *Hub) codexLocalControl(v *View, c *Conv, msg, reply map[string]any) bool {
	switch str(msg, "action") {
	case "runtime":
		var state any
		if p := codexOf(c); p != nil && p.cl != nil && p.cl.Alive() && p.threadID != "" {
			state = p.runtime
		}
		reply["result"] = map[string]any{"state": state}
	case "summary":
		value := str(msg, "summary")
		if h.closing || contextHandoffActive(c) || contextSwitchWaiting(c) {
			reply["error"] = "正在交接或等待換帳戶，請稍後再使用 Codex 工具"
		} else if value != "auto" && value != "concise" && value != "detailed" && value != "none" {
			reply["error"] = "不支援的推理摘要設定"
		} else {
			c.Meta.CodexSummary = value
			c.needSave, c.dirtyHeader = true, true
			reply["result"] = map[string]any{"summary": value}
		}
	default:
		return false
	}
	h.sendTo(v, reply)
	return true
}

func codexRuntimeVersion(c *Conv) string {
	if p := codexOf(c); p != nil {
		return p.runtimeVersion
	}
	return ""
}

// 白名單擷取設定；不保存憑證、指示內容或整份原始通知。
func codexRuntimeSettings(src, prev map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range prev {
		out[k] = v
	}
	for _, k := range []string{"model", "modelProvider", "serviceTier", "cwd", "approvalsReviewer", "summary"} {
		if value, ok := src[k]; ok {
			if s, ok := value.(string); ok {
				out[k] = s
			} else {
				out[k] = nil
			}
		}
	}
	for _, k := range []string{"reasoningEffort", "effort"} {
		if value, ok := src[k]; ok {
			out["effort"], _ = value.(string)
		}
	}
	if value, ok := src["approvalPolicy"]; ok {
		if s, ok := value.(string); ok {
			out["approvalPolicy"] = s
		} else {
			out["approvalPolicy"] = "custom"
		}
	}
	sandbox := src["sandboxPolicy"]
	if sandbox == nil {
		sandbox = src["sandbox"]
	}
	if obj, ok := sandbox.(map[string]any); ok {
		out["sandbox"] = str(obj, "type")
	} else if s, ok := sandbox.(string); ok {
		out["sandbox"] = s
	}
	if mode, ok := src["collaborationMode"].(map[string]any); ok {
		out["mode"] = str(mode, "mode")
	}
	if sources, ok := src["instructionSources"].([]any); ok {
		paths := []string{}
		for _, value := range sources {
			if s, ok := value.(string); ok && s != "" {
				paths = append(paths, s)
			}
		}
		out["instructionSources"] = paths
	}
	return out
}

func (h *Hub) observeCodexRuntime(c *Conv, p *codexProc, method string, params map[string]any) {
	if p.runtime == nil || p.threadID == "" || str(params, "threadId") != p.threadID {
		return
	}
	switch method {
	case "thread/settings/updated":
		settings, ok := params["threadSettings"].(map[string]any)
		if !ok {
			return
		}
		p.runtime = codexRuntimeSettings(settings, p.runtime)
	case "model/rerouted":
		if turn := str(params, "turnId"); turn != "" && turn != p.turnID {
			return
		}
		target := str(params, "toModel")
		if target == "" {
			return
		}
		p.runtime = codexRuntimeSettings(nil, p.runtime)
		p.runtime["reroute"] = map[string]any{"from": str(params, "fromModel"), "to": target, "reason": str(params, "reason")}
	case "turn/started":
		if _, ok := p.runtime["reroute"]; !ok {
			return
		}
		p.runtime = codexRuntimeSettings(nil, p.runtime)
		delete(p.runtime, "reroute")
	default:
		return
	}
	p.runtimeVersion = newID("runtime")
	c.dirtyHeader = true
}
