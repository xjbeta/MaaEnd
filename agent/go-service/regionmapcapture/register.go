package regionmapcapture

import maa "github.com/MaaXYZ/maa-framework-go/v4"

// Register registers the region map capture custom action.
func Register() {
	maa.AgentServerRegisterCustomAction("RegionMapCaptureAction", &Action{})
}
