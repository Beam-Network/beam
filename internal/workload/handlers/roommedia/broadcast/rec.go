package broadcast

import (
	"crypto/sha256"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

const RecordCORSMethods = "GET, OPTIONS"

func ServesRecording(topology *mc.Topology) bool {
	return topology != nil && topology.DeliveryProfile == mc.DeliveryVOD && topology.Protection.Mode == "e2ee"
}

type RecordObject struct {
	Generation int64
	Name       string
}

func ParseRecordObject(rest string) (RecordObject, bool) {
	directory, name, ok := strings.Cut(rest, "/")
	if !ok || len(directory) < 2 || directory[0] != 'g' {
		return RecordObject{}, false
	}
	generation, err := strconv.ParseInt(directory[1:], 10, 64)
	if err != nil || "g"+strconv.FormatInt(generation, 10) != directory || generation < 1 || generation > mc.RecordingMaxGenerations {
		return RecordObject{}, false
	}
	if name != "recording.json" && !mc.RecordIndexURIPattern.MatchString(name) && !mc.RecordTimelineURIPattern.MatchString(name) &&
		!mc.RecordChunkURIPattern.MatchString(name) {
		return RecordObject{}, false
	}
	return RecordObject{Generation: generation, Name: name}, true
}

func (o RecordObject) Path() string { return "g" + strconv.FormatInt(o.Generation, 10) + "/" + o.Name }

func (o RecordObject) Media() bool { return strings.HasSuffix(o.Name, ".sfr") }

func (o RecordObject) Immutable() bool {
	return o.Media() || mc.RecordTimelineURIPattern.MatchString(o.Name)
}

func (o RecordObject) ContentType() string {
	if o.Media() {
		return ContentTypeOctets
	}
	return ContentTypeJSON
}

const RecordRewrittenTTL = time.Minute

func (o RecordObject) CacheControl() string {
	if o.Immutable() {
		return CacheImmutable
	}
	return "public, max-age=60"
}

func (o RecordObject) Class() string {
	if o.Media() {
		return mc.ClassSD
	}
	return mc.ClassAudio
}

type RecordAuth struct {
	mu     sync.Mutex
	tokens map[[sha256.Size]byte]recordViewer
}

type recordViewer struct {
	nonce, identity, kind, role string
	issued, expires             int64
}

const recordAuthMax = 100_000

func (a *RecordAuth) Authorize(node *Node, request *http.Request, now time.Time) (HLSAccess, int, string) {
	token := Bearer(request)
	if token == "" {
		return HLSAccess{}, http.StatusUnauthorized, mc.ErrTokenMalformed
	}
	if node.Expired(now) {
		return HLSAccess{}, http.StatusServiceUnavailable, "topology_expired"
	}
	digest := sha256.Sum256([]byte(token))
	a.mu.Lock()
	viewer, cached := a.tokens[digest]
	a.mu.Unlock()
	if cached && now.Unix() >= viewer.expires {
		cached = false
	}
	if !cached {
		claims, err := node.VerifyToken(token, now)
		if err != nil {
			code := mc.TokenErrorCode(err)
			if code == "" {
				code = mc.ErrTokenMalformed
			}
			return HLSAccess{}, http.StatusUnauthorized, code
		}
		if strings.HasPrefix(claims.KeyID, mc.ServiceKeyIDPrefix) && strings.HasPrefix(claims.Identity, mc.NodeIdentityPrefix) {
			child := strings.TrimPrefix(claims.Identity, mc.NodeIdentityPrefix)
			if !node.IsChild(child) {
				return HLSAccess{}, http.StatusForbidden, mc.ErrTokenRoleForbidden
			}
			return HLSAccess{Child: child}, 0, ""
		}
		if err := mc.AuthorizeToken(claims, mc.RoleSubscribe, ""); err != nil {
			return HLSAccess{}, http.StatusForbidden, mc.TokenErrorCode(err)
		}
		viewer = recordViewer{nonce: claims.Nonce, identity: claims.Identity, kind: mc.ParticipantKindOf(claims), role: claims.Role,
			issued: claims.IssuedAt, expires: claims.Expires}
		a.remember(digest, viewer, now)
	}
	if node.Revoked(viewer.nonce, viewer.identity, now) {
		return HLSAccess{}, http.StatusUnauthorized, mc.ErrTokenRevoked
	}
	return HLSAccess{Nonce: viewer.nonce, Identity: viewer.identity, Kind: viewer.kind, Role: viewer.role, TokenIAT: viewer.issued,
		Token: token}, 0, ""
}

func (a *RecordAuth) remember(digest [sha256.Size]byte, viewer recordViewer, now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.tokens == nil {
		a.tokens = map[[sha256.Size]byte]recordViewer{}
	}
	if len(a.tokens) >= recordAuthMax {
		for key, entry := range a.tokens {
			if now.Unix() >= entry.expires {
				delete(a.tokens, key)
			}
		}
		if len(a.tokens) >= recordAuthMax {
			a.tokens = map[[sha256.Size]byte]recordViewer{}
		}
	}
	a.tokens[digest] = viewer
}
