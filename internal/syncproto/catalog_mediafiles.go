package syncproto

// 遠端檔案只交給媒體套件的受限處理者，不走本機可瀏覽任意目錄的指令。
func init() {
	RegisterCommand("fileFetch", CommandSpec{RouteOwner, conv(map[string]field{"requestId": reqField(fString), "path": reqField(fString)})})
	RegisterCommand("listFiles", CommandSpec{RouteOwner, conv(map[string]field{"requestId": reqField(fString), "path": optField(fStringOpt)})})
	RegisterCommand("fileSearch", CommandSpec{RouteOwner, conv(map[string]field{"requestId": reqField(fString), "query": reqField(fString)})})
	RegisterOutputs("fileFetch", "fileRef")
	RegisterOutputs("listFiles", "files")
	RegisterOutputs("fileSearch", "fileSearch")
	for _, name := range []string{"fileFetch", "listFiles", "fileSearch"} {
		registerTier(name, func(map[string]any, TierFacts, bool) Tier { return tier2 })
	}
}
