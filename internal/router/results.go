package router

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"strings"

	"github.com/Silo-Community/silo-plugins-requests-seerr/internal/seerr"
	pb "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/fulfillment"
)

// An enabled 4K destination is also an automatic target when the host
// authorizes that tier. Each version remains independently requestable.
func variant(uhd, negotiated bool) *pb.FulfillmentVariant {
	v := &pb.FulfillmentVariant{Id: "standard", Label: "Standard", IsDefault: true}
	if uhd {
		v.Id, v.Label = "uhd", "4K"
	}
	if !negotiated {
		v.Is_4K, v.IsDefault = uhd, !uhd
		return v
	}
	v.Requestable = true
	v.ResultId = v.Id
	if uhd {
		v.Attributes = &pb.FulfillmentAttributes{Height: 2160}
	} else {
		v.Attributes = &pb.FulfillmentAttributes{MaxHeight: 2159}
	}
	return v
}

func matchesOffer(host *pb.FulfillmentHost, a *pb.FulfillmentAction, c Connection) bool {
	if a == nil || fulfillment.ValidateAction(host, a) != nil {
		return false
	}
	uhd := a.VariantId == "uhd"
	v := variant(uhd, host != nil)
	return (!uhd || c.Supports4K) && (a.VariantId == "" || a.VariantId == v.Id) && a.ResultId == v.ResultId &&
		fulfillment.EqualRequirements(a.Attributes, v.Attributes)
}

func serviceAddress(c *pb.RouterConnection) string {
	base := strings.TrimRight(strings.TrimSpace(c.BaseUrl), "/")
	if base == "" {
		return c.Id
	}
	u, err := url.Parse(base)
	if err != nil {
		return base
	}
	u.Host = strings.ToLower(u.Host)
	switch u.Scheme {
	case "http":
		u.Host = strings.TrimSuffix(u.Host, ":80")
	case "https":
		u.Host = strings.TrimSuffix(u.Host, ":443")
	}
	return u.String()
}

// Keep the key stable when an administrator corrects a preset on retry.
// Requester email and credentials can change and are never stored in a job.
func orderKey(c *pb.RouterConnection, requestID string, d *pb.RequestDescriptor, version string) string {
	seasons, _ := seerr.RequestSeasons(d.GetSeasons())
	scope, _ := json.Marshal([]any{serviceAddress(c), c.Id, requestID, d.GetRequesterUserId(), d.GetRequesterProfileId(), d.GetMediaType(), d.GetExternalIds()["tmdb"], seasons, version})
	hash := sha256.Sum256(scope)
	return hex.EncodeToString(hash[:])
}

func validJob(c *pb.RouterConnection, requestID string, d *pb.RequestDescriptor, job *pb.FulfillmentJob) bool {
	if !fulfillment.UsesResults(job) {
		// Older hosts could project the 4K flag into an exact height.
		return true
	}
	v := variant(job.GetVariantId() == "uhd", true)
	return job.VariantId == v.Id && job.ResultId == v.ResultId &&
		fulfillment.EqualRequirements(job.Attributes, v.Attributes) &&
		job.Key == orderKey(c, requestID, d, v.Id) &&
		job.Recovery != nil && !job.Recovery.ReplaySafe && fulfillment.ValidateRecovery(job) == nil
}
