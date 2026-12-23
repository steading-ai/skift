package transport

// WireGuardPortOf is the UDP port the node's tsnet server was given.
func WireGuardPortOf(t *Tailnet) uint16 { return t.ts.Port }
