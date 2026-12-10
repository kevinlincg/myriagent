package syncproto

func init() {
	base := func(extra map[string]field) CommandSpec {
		f := map[string]field{"cmd": reqField(fString), "deviceId": reqField(fDeviceID)}
		for k, v := range extra {
			f[k] = v
		}
		return CommandSpec{Route: RouteDevice, fields: f}
	}
	choice := func(values ...string) field { return field{kind: fEnum, required: true, enum: values} }
	RegisterCommand("scheduleAction", base(map[string]field{"path": textN(512, true), "action": choice("run", "stop", "enable", "disable")}))
	RegisterCommand("scheduleAgent", base(map[string]field{"path": textN(512, true), "task": choice("diagnose", "explain", "retime", "retire", "custom"), "note": {kind: fStringOpt, max: 4000}, "accountId": optField(fStringOpt)}))
	RegisterCommand("timedSave", base(map[string]field{"id": {kind: fStringOpt, max: 64}, "conversation": textN(64, true), "newConversation": optField(fBool), "whenKind": choice("daily", "weekdays", "every", "at", "cron"), "whenValue": textN(128, true), "text": {kind: fStringOpt, max: 20000}, "label": {kind: fStringOpt, max: 200}}))
	RegisterCommand("timedAction", base(map[string]field{"id": textN(64, true), "action": choice("run", "pause", "resume", "delete")}))
}
