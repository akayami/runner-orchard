package worker

// ACPower reports whether the Mac draws from AC power; nil when unknown.
func ACPower() *bool { return darwinACPower() }
