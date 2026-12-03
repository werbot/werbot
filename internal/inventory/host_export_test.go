package inventory

// SetHostSerials makes the next host serial draws of h return serials in order.
func SetHostSerials(h *Hosts, serials ...uint64) {
	h.serial = func() uint64 {
		s := serials[0]
		serials = serials[1:]
		return s
	}
}

// HostExpirySchedule and HostExpiryJobOpts are those of the host_cert.expiry job.
var (
	HostExpirySchedule = hostExpirySchedule
	HostExpiryJobOpts  = hostExpiryJobOpts
)
