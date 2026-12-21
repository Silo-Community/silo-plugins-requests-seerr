package router

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/Silo-Community/silo-plugins-requests-seerr/internal/seerr"
	pb "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"
)

// The API account is known at planning time. The requester email may
// first arrive at Submit, and a mapped user might not exist in Seerr yet.
// Reserve a stable reference for that case. Preview never provisions users.
func planOwner(ctx context.Context, c *pb.RouterConnection, j *pb.FulfillmentJob, owners map[string]int) (*pb.FulfillmentRecovery, error) {
	if connectionFromRouter(c).Mapped {
		return &pb.FulfillmentRecovery{OwnerBinding: []byte("mapped:" + j.Key)}, nil
	}
	id := owners[c.Id]
	if id == 0 {
		var err error
		id, err = seerr.AuthenticatedUserID(ctx, httpclient.New(c.BaseUrl, c.ApiKey, nil))
		if err != nil {
			return nil, err
		}
		owners[c.Id] = id
	}
	return &pb.FulfillmentRecovery{OwnerBinding: []byte("admin:" + itoa(id))}, nil
}

func adminOwner(job *pb.FulfillmentJob) int {
	owner, ok := strings.CutPrefix(string(job.GetRecovery().GetOwnerBinding()), "admin:")
	id, err := strconv.Atoi(owner)
	if !ok || err != nil || id < 1 || itoa(id) != owner {
		return 0
	}
	return id
}

// A job key scopes an order to its destination, Silo requester and title.
// Keep the effective Seerr user on that key across retries with corrected
// settings. A status lookup also has to match the submitted operation.
type ownerRecord struct {
	Operation string   `json:"operation"`
	Previous  []string `json:"previous,omitempty"`
	ID        int      `json:"id"`
	AsUser    bool     `json:"as_user,omitempty"`
	Claimed   bool     `json:"claimed,omitempty"`
}

type ownerStore interface {
	ReadInstanceState(context.Context, string) ([]byte, bool, error)
	UpdateInstanceState(context.Context, string, func([]byte, bool) ([]byte, error)) error
}

func (s *Server) ownerStore() ownerStore {
	if s.owners != nil {
		return s.owners
	}
	if host := runtime.Host(); host != nil {
		return host
	}
	return nil
}

var errOwnerUnknown = errors.New("cannot establish the original Seerr owner")

// Use the 256 possible first bytes of the job digest to distribute
// independent orders across the host's bounded versioned state. Never
// evict an unconfirmed order to make room for a new one.
func ownerBucket(job *pb.FulfillmentJob) string {
	return "request-owners-" + job.Key[:2]
}

func readOwners(raw []byte, found bool) (map[string]ownerRecord, error) {
	records := make(map[string]ownerRecord)
	if found && (json.Unmarshal(raw, &records) != nil || records == nil) {
		return nil, errOwnerUnknown
	}
	return records, nil
}

// Compare and update a single entry even when other servers modify the
// same bucket concurrently. No network calls are made in the update.
func changeOwner(ctx context.Context, store ownerStore, job *pb.FulfillmentJob, update func(ownerRecord) (ownerRecord, error)) error {
	if store == nil {
		return errOwnerUnknown
	}
	return store.UpdateInstanceState(ctx, ownerBucket(job), func(raw []byte, found bool) ([]byte, error) {
		records, err := readOwners(raw, found)
		if err != nil {
			return nil, err
		}
		next, err := update(records[job.Key])
		if err != nil {
			return nil, err
		}
		records[job.Key] = next
		return json.Marshal(records)
	})
}

func (s *Server) savedOwner(ctx context.Context, op *pb.FulfillmentOperation) int {
	j := op.Job
	if id := adminOwner(j); id > 0 {
		return id
	}
	store := s.ownerStore()
	if store == nil || op.OperationKey == "" || string(j.Recovery.OwnerBinding) != "mapped:"+j.Key {
		return 0
	}
	raw, found, err := store.ReadInstanceState(ctx, ownerBucket(j))
	if err != nil || !found {
		return 0
	}
	records, err := readOwners(raw, found)
	rec := records[j.Key]
	if err != nil || !rec.Claimed || rec.Operation != op.OperationKey {
		return 0
	}
	return rec.ID
}

// A claim precedes even account creation. An interrupted or concurrent
// attempt cannot write again, switch owners or claim there was no write.
type ownerClaim struct {
	store  ownerStore
	op     *pb.FulfillmentOperation
	record ownerRecord
}

func (s *Server) claimMapped(ctx context.Context, op *pb.FulfillmentOperation) (*ownerClaim, error) {
	claim := &ownerClaim{store: s.ownerStore(), op: op}
	if op.OperationKey == "" || string(op.Job.GetRecovery().GetOwnerBinding()) != "mapped:"+op.Job.Key {
		return nil, errOwnerUnknown
	}
	err := changeOwner(ctx, claim.store, op.Job, func(prev ownerRecord) (ownerRecord, error) {
		if prev.Operation == op.OperationKey && prev.Claimed || slices.Contains(prev.Previous, op.OperationKey) {
			return prev, errOwnerUnknown
		}
		// Only the host can authorize a new operation after a terminal
		// failure. Keep the account and fence late calls for older keys.
		if prev.Operation != "" && prev.Operation != op.OperationKey {
			prev.Previous = append(prev.Previous, prev.Operation)
		}
		prev.Claimed = true
		prev.Operation = op.OperationKey
		claim.record = prev
		return prev, nil
	})
	return claim, err
}

func (claim *ownerClaim) save(ctx context.Context, next ownerRecord) error {
	err := changeOwner(ctx, claim.store, claim.op.Job, func(prev ownerRecord) (ownerRecord, error) {
		if !prev.Claimed || prev.Operation != claim.record.Operation {
			return prev, errOwnerUnknown
		}
		return next, nil
	})
	if err == nil {
		claim.record = next
	}
	return err
}

func (claim *ownerClaim) release(ctx context.Context) error {
	next := claim.record
	next.Claimed = false
	return claim.save(ctx, next)
}

// Resolve a mapped order without assuming that a missing or changed email
// points at the same account on a later attempt. On a retry the original
// binding wins, including when the first order used the API account.
func (claim *ownerClaim) resolve(ctx context.Context, client *httpclient.Client, c Connection, email string, uhd bool) (wrote bool, err error) {
	record := claim.record
	if record.ID > 0 {
		if record.AsUser {
			u, err := seerr.FindUserByEmail(ctx, client, email)
			if err != nil {
				return false, err
			}
			if u == nil || u.ID != record.ID {
				return false, errMappingUnavailable
			}
		} else if id, err := seerr.AuthenticatedUserID(ctx, client); err != nil {
			return false, err
		} else if id != record.ID || c.RequireMappedUser {
			return false, errMappingUnavailable
		}
		return false, nil
	}
	record.ID, wrote, err = mappedUser(ctx, client, c, email, uhd)
	if err == nil {
		record.AsUser = true
	} else if c.RequireMappedUser {
		return wrote, err
	} else {
		record.ID, err = seerr.AuthenticatedUserID(ctx, client)
		if err != nil {
			return wrote, err
		}
	}
	return wrote, claim.save(ctx, record)
}
