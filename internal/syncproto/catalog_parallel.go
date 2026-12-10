package syncproto

func init() {
	RegisterCommand("parallelTask", CommandSpec{RouteOwner, conv(map[string]field{"text": reqField(fText)})})
	RegisterOutputs("parallelTask", "parallelTaskCreated", "sendRejected")
	registerTier("parallelTask", func(_ map[string]any, f TierFacts, server bool) Tier { return agentInput(f.Mode, server) })
}
