package dispatch

// What e2e_test.go (package dispatch_test) needs from the rig in dispatch_test.go.

const AgentToken = agentToken

var NewRig = newRig

func (r *rig) URLs() [2]string    { return r.urls }
func (r *rig) Queue(ids ...int64) { r.queue(ids...) }
func (r *rig) Poll()              { r.t.Helper(); r.poll() }
func (r *rig) Reconcile()         { r.t.Helper(); r.reconcile() }
func (r *rig) States() string     { r.t.Helper(); return r.states() }
func (r *rig) Hosts() ([]HostStatus, error) {
	return r.pods[0].store.Hosts(r.t.Context())
}
