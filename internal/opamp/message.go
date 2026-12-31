package opamp

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"time"

	"github.com/open-telemetry/opamp-go/protobufs"

	"github.com/code6x/opamp-roam/internal/agents"
	"github.com/code6x/opamp-roam/internal/render"
)

const (
	uidSize      = 16
	capabilities = uint64(protobufs.ServerCapabilities_ServerCapabilities_AcceptsStatus |
		protobufs.ServerCapabilities_ServerCapabilities_OffersRemoteConfig)
)

// apply puts a message into the state of its agent. In a message that is not full, a part that is
// missing did not change.
func apply(a *agents.Agent, msg *protobufs.AgentToServer, full bool) {
	if status := msg.RemoteConfigStatus; status != nil {
		a.SetReport(agents.Report{Hash: status.LastRemoteConfigHash, Result: result(status.Status),
			Reason: status.ErrorMessage, Full: full})
	} else if full {
		a.SetReport(agents.Report{Full: true})
	}
	if health := msg.Health; health != nil {
		healthy, about := health.Healthy, health.Status
		if !healthy && health.LastError != "" {
			about = health.LastError
		}
		a.SetHealth(&healthy, about)
	} else if full {
		a.SetHealth(nil, "")
	}
	if msg.AgentDescription != nil {
		a.SetVersion(version(msg.AgentDescription))
	}
}

// hasAll tells if each part is there that this server uses and that the capabilities of the agent promise. The
// Go client leaves out its health in the first message on a new connection.
func hasAll(msg *protobufs.AgentToServer) bool {
	return msg.AgentDescription != nil &&
		(msg.RemoteConfigStatus != nil || msg.Capabilities&reportsConfig == 0) &&
		(msg.Health != nil || msg.Capabilities&reportsHealth == 0)
}

func result(status protobufs.RemoteConfigStatuses) agents.Result {
	switch status {
	case protobufs.RemoteConfigStatuses_RemoteConfigStatuses_APPLIED:
		return agents.ResultApplied
	case protobufs.RemoteConfigStatuses_RemoteConfigStatuses_APPLYING:
		return agents.ResultApplying
	case protobufs.RemoteConfigStatuses_RemoteConfigStatuses_FAILED:
		return agents.ResultFailed
	}
	return ""
}

func version(d *protobufs.AgentDescription) string {
	for _, attributes := range [][]*protobufs.KeyValue{d.IdentifyingAttributes, d.NonIdentifyingAttributes} {
		for _, attribute := range attributes {
			if attribute.GetKey() == "service.version" {
				return attribute.GetValue().GetStringValue()
			}
		}
	}
	return ""
}

func remoteConfig(config *render.Config) *protobufs.AgentRemoteConfig {
	files := make(map[string]*protobufs.AgentConfigObject, len(config.Files))
	for _, file := range config.Files {
		files[file.Key] = &protobufs.AgentConfigObject{Body: file.Body, ContentType: file.Type}
	}
	hash, _ := hex.DecodeString(config.Hash) // it was written by the renderer
	return &protobufs.AgentRemoteConfig{Config: &protobufs.AgentConfigMap{ConfigMap: files}, ConfigHash: hash}
}

func badUID(uid []byte) *protobufs.ServerToAgent {
	return &protobufs.ServerToAgent{
		InstanceUid: uid,
		ErrorResponse: &protobufs.ServerErrorResponse{
			Type:         protobufs.ServerErrorResponseType_ServerErrorResponseType_BadRequest,
			ErrorMessage: "instance_uid must have 16 bytes",
		},
	}
}

// newUID makes a UUID of version 7, as the specification asks.
func newUID(now time.Time) []byte {
	uid := make([]byte, uidSize)
	_, _ = rand.Read(uid) // it never fails
	var millis [8]byte
	binary.BigEndian.PutUint64(millis[:], uint64(now.UnixMilli()))
	copy(uid, millis[2:])
	uid[6] = 0x70 | uid[6]&0x0f
	uid[8] = 0x80 | uid[8]&0x3f
	return uid
}
