package syncproto

func init() {
	catalog["send"].fields["sendMode"] = enumOpt(false, "queue", "steer")
	RegisterCommand("editQueued", CommandSpec{RouteOwner, conv(map[string]field{"id": reqField(fString), "text": reqField(fText), "requestId": optField(fStringOpt)})})
	RegisterOutputs("editQueued", "editQueuedResult")
	RegisterOutputs("send", "sendAccepted")
	// 編輯後的文字之後會送給代理，層級必須與 send 相同。
	registerTier("editQueued", func(_ map[string]any, f TierFacts, server bool) Tier { return agentInput(f.Mode, server) })
}
