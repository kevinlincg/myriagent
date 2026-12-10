package syncproto

func init() {
	// 手動完整交接沿用網頁既有的立即／本輪結束時機，不允許其他任意值。
	catalog["setAccount"].fields["when"] = enumOpt(false, "now", "turnEnd")
}
