package molten

// Reason names the first unmet condition for Molten writes.
type Reason string

const (
	ReasonOff           Reason = "off"            // [cursor] molten = false
	ReasonNoSpec        Reason = "no-spec"        // the installed version registers no Molten spec
	ReasonSurface       Reason = "surface"        // the surface is not molten or molten?
	ReasonStaleLog      Reason = "stale-log"      // molten? comes from a log of a main process that is gone
	ReasonDaemonMissing Reason = "daemon-missing" // no daemon root, socket or record, or not connected yet
	ReasonPeer          Reason = "peer"           // the root, socket or peer process failed its checks
	ReasonHandshake     Reason = "handshake"      // the daemon's handshake failed
	ReasonVersion       Reason = "version"        // schema revision or Cursor version does not match
)

// Admission is everything the write decision needs. The spec, surface and
// log hint all come from one Recognition, so they cannot disagree. The
// daemon counts only when DaemonOK is set and no DaemonReason is given, so
// a caller that never checked the daemon gets read-only.
type Admission struct {
	Enabled      bool
	Seen         Recognition // from Recognize, made right before the write
	DaemonOK     bool        // checked peer and passed the handshake on the current connection
	DaemonReason Reason      // why the daemon is not usable, when known
}

// Check reports whether Molten may take writes now and, when it may not,
// the first unmet condition.
func (a Admission) Check() (bool, Reason) {
	surface, log := a.Seen.Surface(), a.Seen.Log()
	switch {
	case !a.Enabled:
		return false, ReasonOff
	case a.Seen.Spec() == nil:
		return false, ReasonNoSpec
	case surface != SurfaceMolten && surface != SurfaceMoltenHint:
		return false, ReasonSurface
	case surface == SurfaceMoltenHint && !(log.Verdict == VerdictMolten && log.Current):
		return false, ReasonStaleLog
	case a.DaemonReason != "":
		return false, a.DaemonReason
	case !a.DaemonOK:
		return false, ReasonDaemonMissing
	}
	return true, ""
}
