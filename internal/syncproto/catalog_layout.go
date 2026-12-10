package syncproto

func init() {
	RegisterFeature(FeatureLayout)
	RegisterCommand("deviceLayout", CommandSpec{Route: RouteDevice, fields: map[string]field{
		"cmd": reqField(fString), "deviceId": reqField(fDeviceID), "requestId": textN(64, false),
	}})
	RegisterOutputs("deviceLayout", "deviceLayoutState")
}
