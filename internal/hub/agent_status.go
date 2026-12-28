package hub

type agentMetrics struct {
	version  string
	cpu      float64
	memUsed  int64
	memTotal int64
	hasInfo  bool
}

func (h *Hub) agentStatus(device string) (online, stopped bool, metrics agentMetrics) {
	h.mu.Lock()
	defer h.mu.Unlock()
	a := h.agents[device]
	if a == nil {
		return false, false, metrics
	}
	online = h.now().Sub(a.seen) <= h.seconds("agent_offline_stop_sec")
	stopped = a.stopped
	if a.info != nil {
		metrics.hasInfo = true
		metrics.version, _ = a.info["version"].(string)
		metrics.cpu, _ = a.info["cpu"].(float64)
		metrics.memUsed, _ = a.info["mem_used"].(int64)
		metrics.memTotal, _ = a.info["mem_total"].(int64)
	}
	return online, stopped, metrics
}
