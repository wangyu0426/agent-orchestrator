package compatwire

import (
	"cmp"
	"maps"
	"slices"
)

// HelloVersion is the format of the hello itself, which must be readable before
// anything is negotiated.
const HelloVersion = 1

const (
	maxHelloEntries = 64
	nonceHexLength  = 32
)

// Role names one end of a local channel.
type Role string

// The roles. Every channel joins the controller to one other role.
const (
	RoleController     Role = "controller"
	RoleChatHost       Role = "chat_host"
	RolePTYHost        Role = "pty_host"
	RoleSCMPoller      Role = "scm_poller"
	RoleDeployExecutor Role = "deploy_executor"
)

func (r Role) valid() bool {
	switch r {
	case RoleController, RoleChatHost, RolePTYHost, RoleSCMPoller, RoleDeployExecutor:
		return true
	default:
		return false
	}
}

// Version is an exact protocol version.
type Version struct {
	Major uint32 `json:"major"`
	Minor uint32 `json:"minor"`
}

// VersionRange is an inclusive range of minors within one major.
type VersionRange struct {
	Major    uint32 `json:"major"`
	MinMinor uint32 `json:"min_minor"`
	MaxMinor uint32 `json:"max_minor"`
}

// LevelRange is an inclusive range of levels of one capability or schema.
// Levels start at 1.
type LevelRange struct {
	Min uint32 `json:"min"`
	Max uint32 `json:"max"`
}

func (r LevelRange) contains(level uint32) bool { return r.Min <= level && level <= r.Max }

func (r LevelRange) overlaps(other LevelRange) bool { return r.Min <= other.Max && other.Min <= r.Max }

// Tuple is an exact combination that a build has been tested with.
type Tuple struct {
	Protocol     Version           `json:"protocol"`
	Capabilities map[string]uint32 `json:"capabilities,omitempty"`
	Schemas      map[string]uint32 `json:"schemas,omitempty"`
}

func (t Tuple) equal(other Tuple) bool {
	return t.Protocol == other.Protocol && maps.Equal(t.Capabilities, other.Capabilities) &&
		maps.Equal(t.Schemas, other.Schemas)
}

// Hello is the first message each side sends. Ranges say what a build can
// parse. Tested says which exact combinations it may run.
type Hello struct {
	HelloVersion  int                   `json:"hello_version"`
	Role          Role                  `json:"role"`
	PeerRole      Role                  `json:"peer_role"`
	InstanceNonce string                `json:"instance_nonce"`
	BuildDigest   string                `json:"build_digest"`
	Protocols     []VersionRange        `json:"protocols"`
	Capabilities  map[string]LevelRange `json:"capabilities,omitempty"`
	Mandatory     []string              `json:"mandatory,omitempty"`
	Schemas       map[string]LevelRange `json:"schemas,omitempty"`
	Tested        []Tuple               `json:"tested"`
}

// EncodeHello validates h and returns its canonical payload.
func EncodeHello(h Hello) ([]byte, error) {
	if err := h.validate(); err != nil {
		return nil, err
	}
	return encodeControl(h)
}

// DecodeHello decodes and validates a hello payload. It ignores unknown fields
// so a newer build can add optional ones. A new requirement must be expressed
// as a mandatory capability, which an older reader rejects.
func DecodeHello(payload []byte) (Hello, error) {
	var h Hello
	if err := decodeControl(payload, false, &h); err != nil {
		return Hello{}, err
	}
	if err := h.validate(); err != nil {
		return Hello{}, err
	}
	return h, nil
}

func (h Hello) validate() error {
	switch {
	case h.HelloVersion != HelloVersion:
		return reject(CodeNoCommonProtocol, "hello version %d, want %d", h.HelloVersion, HelloVersion)
	case !h.Role.valid() || !h.PeerRole.valid() || (h.Role == RoleController) == (h.PeerRole == RoleController):
		return reject(CodeWrongRole, "no channel joins %.64q to %.64q", h.Role, h.PeerRole)
	case !isLowerHex(h.InstanceNonce, nonceHexLength):
		return reject(CodeMalformed, "instance nonce is not %d lowercase hex digits", nonceHexLength)
	case !validDigest(h.BuildDigest):
		return reject(CodeMalformed, "invalid build digest")
	case len(h.Protocols) == 0 || len(h.Tested) == 0:
		return reject(CodeMalformed, "protocols and tested must not be empty")
	case max(len(h.Protocols), len(h.Tested), len(h.Capabilities), len(h.Mandatory), len(h.Schemas)) > maxHelloEntries:
		return reject(CodeMalformed, "a list exceeds %d entries", maxHelloEntries)
	}
	majors := map[uint32]bool{}
	for _, r := range h.Protocols {
		if r.MinMinor > r.MaxMinor || majors[r.Major] {
			return reject(CodeMalformed, "invalid or repeated range for major %d", r.Major)
		}
		majors[r.Major] = true
	}
	for _, ranges := range []map[string]LevelRange{h.Capabilities, h.Schemas} {
		for name, r := range ranges {
			if !validName(name) || r.Min == 0 || r.Min > r.Max {
				return reject(CodeMalformed, "invalid range for %.64q", name)
			}
		}
	}
	seen := map[string]bool{}
	for _, name := range h.Mandatory {
		if _, declared := h.Capabilities[name]; !declared || seen[name] {
			return reject(CodeMalformed, "mandatory %.64q is repeated or undeclared", name)
		}
		seen[name] = true
	}
	for _, tuple := range h.Tested {
		if !h.supports(tuple.Protocol) || !within(tuple.Capabilities, h.Capabilities) || !within(tuple.Schemas, h.Schemas) {
			return reject(CodeMalformed, "tested tuple is outside the declared ranges")
		}
	}
	return nil
}

func (h Hello) supports(v Version) bool {
	return slices.ContainsFunc(h.Protocols, func(r VersionRange) bool {
		return r.Major == v.Major && r.MinMinor <= v.Minor && v.Minor <= r.MaxMinor
	})
}

func within(levels map[string]uint32, ranges map[string]LevelRange) bool {
	for name, level := range levels {
		if r, declared := ranges[name]; !declared || !r.contains(level) {
			return false
		}
	}
	return true
}

// Negotiate selects the highest tuple that both builds have tested, or rejects.
// authenticatedPeer is the remote role established by the transport, never by
// the remote hello. Both sides compute the same selection independently.
func Negotiate(local, remote Hello, authenticatedPeer Role) (*Session, error) {
	if err := local.validate(); err != nil {
		return nil, err
	}
	if err := remote.validate(); err != nil {
		return nil, err
	}
	if remote.Role != authenticatedPeer || remote.Role != local.PeerRole || remote.PeerRole != local.Role {
		return nil, reject(CodeWrongRole, "%s expecting %s met %s expecting %s (authenticated as %.64q)",
			local.Role, local.PeerRole, remote.Role, remote.PeerRole, authenticatedPeer)
	}
	if local.InstanceNonce == remote.InstanceNonce {
		return nil, reject(CodeReflectedHello, "peer presented the local instance nonce")
	}
	if err := checkMandatory(local, remote); err != nil {
		return nil, err
	}
	if err := checkMandatory(remote, local); err != nil {
		return nil, err
	}
	if !shareProtocol(local, remote) {
		return nil, reject(CodeNoCommonProtocol, "protocol ranges do not overlap")
	}
	for _, name := range sortedKeys(local.Schemas) {
		if r, shared := remote.Schemas[name]; shared && !r.overlaps(local.Schemas[name]) {
			return nil, reject(CodeDisjointRange, "schema %q", name)
		}
	}

	var best *Tuple
	for i, tuple := range local.Tested {
		if !includesAll(tuple, local.Mandatory) || !includesAll(tuple, remote.Mandatory) ||
			!slices.ContainsFunc(remote.Tested, tuple.equal) {
			continue
		}
		if best == nil || compareTuples(tuple, *best) > 0 {
			best = &local.Tested[i]
		}
	}
	if best == nil {
		return nil, reject(CodeNoTestedTuple, "ranges overlap but no combination was tested by both builds")
	}
	return &Session{
		local: Sender{Role: local.Role, InstanceNonce: local.InstanceNonce},
		peer:  Sender{Role: remote.Role, InstanceNonce: remote.InstanceNonce},
		tuple: Tuple{
			Protocol:     best.Protocol,
			Capabilities: maps.Clone(best.Capabilities),
			Schemas:      maps.Clone(best.Schemas),
		},
		peerBuild: remote.BuildDigest,
	}, nil
}

func checkMandatory(from, by Hello) error {
	for _, name := range from.Mandatory {
		r, declared := by.Capabilities[name]
		if !declared {
			return reject(CodeUnknownMandatory, "%s requires %q, unknown to %s", from.Role, name, by.Role)
		}
		if !r.overlaps(from.Capabilities[name]) {
			return reject(CodeDisjointRange, "mandatory capability %q", name)
		}
	}
	return nil
}

func shareProtocol(a, b Hello) bool {
	for _, ra := range a.Protocols {
		for _, rb := range b.Protocols {
			if ra.Major == rb.Major && ra.MinMinor <= rb.MaxMinor && rb.MinMinor <= ra.MaxMinor {
				return true
			}
		}
	}
	return false
}

func includesAll(tuple Tuple, names []string) bool {
	for _, name := range names {
		if _, included := tuple.Capabilities[name]; !included {
			return false
		}
	}
	return true
}

// compareTuples is a total order, so both sides agree on "highest": protocol
// version, then capabilities, then schemas.
func compareTuples(a, b Tuple) int {
	return cmp.Or(
		cmp.Compare(a.Protocol.Major, b.Protocol.Major),
		cmp.Compare(a.Protocol.Minor, b.Protocol.Minor),
		compareLevels(a.Capabilities, b.Capabilities),
		compareLevels(a.Schemas, b.Schemas),
	)
}

// compareLevels prefers more entries, then the higher level at the first name,
// in byte order, where the two differ. A missing entry counts as level 0.
func compareLevels(a, b map[string]uint32) int {
	if c := cmp.Compare(len(a), len(b)); c != 0 {
		return c
	}
	union := maps.Clone(a)
	if union == nil {
		return 0 // equal lengths, so both are empty
	}
	maps.Copy(union, b)
	for _, name := range sortedKeys(union) {
		if c := cmp.Compare(a[name], b[name]); c != 0 {
			return c
		}
	}
	return 0
}
