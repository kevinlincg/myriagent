package syncproto

// 媒體套件（W2-MEDIA）的型錄：網頁上傳的檔（addUploaded、voiceMessage 的錄音、conversationCreate 的 uploads）與移除上傳的附件（att1）。
// 層級照 RemoteTierRules：addUploaded、removeAttachment 是 1；voiceMessage 辨識後就是一則 send，層級同代理輸入。

func init() {
	RegisterCommand("addUploaded", CommandSpec{RouteOwner, conv(map[string]field{"uploads": custom(true, checkUploads)})})
	RegisterCommand("voiceMessage", CommandSpec{RouteOwner, conv(map[string]field{"uploads": custom(true, checkUploads)})})
	RegisterCommand("removeAttachment", CommandSpec{RouteOwner, conv(map[string]field{"id": reqField(fString)})})
	catalog["conversationCreate"].fields["uploads"] = custom(false, checkUploads)

	RegisterOutputs("voiceMessage", "sendRejected")
	RegisterFeature(FeatureMedia)
	RegisterFeature(FeatureAtt)

	registerTier("addUploaded", func(map[string]any, TierFacts, bool) Tier { return tier1 })
	registerTier("removeAttachment", func(map[string]any, TierFacts, bool) Tier { return tier1 })
	registerTier("voiceMessage", func(_ map[string]any, f TierFacts, server bool) Tier { return agentInput(f.Mode, server) })
}

// checkUploads：uploads 的形狀照 RemoteCommandShapeRules（比 fUploads 嚴：1～20 筆、id 照 UploadIdRules、size 是整數、sha256 小寫十六進位）
func checkUploads(v any) error {
	_, err := ParseUploadClaims(v)
	return err
}
