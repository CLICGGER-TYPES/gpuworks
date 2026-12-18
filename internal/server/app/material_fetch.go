//go:build linux && dqlite

package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/materialsync"
	"gpuworks.ai/gpuworks/internal/server/store"
)

type materialFetchGuardKey struct{}

// withMaterialFetchGuard attaches guard to ctx so askMaterialHolder enforces
// the per-holder concurrency cap (ADR 0148 decision 5).
func withMaterialFetchGuard(ctx context.Context, guard *materialsync.FetchGuard) context.Context {
	if guard == nil {
		return ctx
	}
	return context.WithValue(ctx, materialFetchGuardKey{}, guard)
}

func materialFetchGuardFrom(ctx context.Context) *materialsync.FetchGuard {
	guard, _ := ctx.Value(materialFetchGuardKey{}).(*materialsync.FetchGuard)
	return guard
}

// A member that needs the bytes of a material file it has not received yet
// (a benchmark tokenizer uploaded to another member, ADR 0120 decision 2.3)
// fetches them from a member that holds them. The holders come from the
// replicated database, as hints: the receipts other members recorded for
// the digest and the local replicas members indexed (ADR 0120 decision 1.3,
// with no separate file-to-member table). A hint can be stale, so each
// holder is asked in turn and its bytes are checked against the digest
// before any of them is used.

// errMaterialNotHeld is a fetch that found no reachable member holding the
// bytes; it wraps no transport error of its own.
var errMaterialNotHeld = errors.New("no reachable member holds the material")

// fetchMaterialFromHolders reads the bytes of one digest among holders, at
// most limit of them, from the first holder other than this member that
// answers with exactly those bytes. tried lists each holder asked and why it
// did not count, for the caller's log; the error is errMaterialNotHeld when
// none did.
func fetchMaterialFromHolders(ctx context.Context, st *store.Store, bundle *enrollmentBundle, holders []store.MaterialHolder, limit int64) (raw []byte, digest string, tried []string, err error) {
	digest, tried, err = streamMaterialFromHolders(ctx, st, bundle, holders, limit, func(digest string, body io.Reader, size int64) error {
		raw, err = readMaterialBody(body, digest, size, limit)
		return err
	})
	return raw, digest, tried, err
}

// streamMaterialFromHolders asks holders in turn, skipping this member, for
// the bytes of their digest, at most limit of them, and hands the body of the
// first that answers to take, which reads it and checks it against the
// digest and size (the answer's length, -1 when it gave none). Only current
// members are asked: a hint naming any other member is ignored (ADR 0148
// decision 8). tried lists each holder asked and why it did not count. A
// fetch nothing served ends with the outcome of decision 8: a
// *memberdata.NoVerdictError, a *memberdata.ReadForbiddenError, or a
// *materialNotHeldError, which is errMaterialNotHeld.
func streamMaterialFromHolders(ctx context.Context, st *store.Store, bundle *enrollmentBundle, holders []store.MaterialHolder, limit int64, take func(digest string, body io.Reader, size int64) error) (digest string, tried []string, err error) {
	self, _, _, grant, err := materialSenderMembers(ctx, st, bundle)
	if err != nil {
		return "", nil, err
	}
	members := grant.Authorized()
	live := make(map[uint64]store.ClusterTransportMember, len(members))
	for _, member := range members {
		live[member.ID] = member
	}
	var answers []materialHolderAnswer
	for _, holder := range holders {
		if holder.MemberID == self {
			// This member was asked because it lacks the bytes.
			continue
		}
		member, ok := live[holder.MemberID]
		if !ok {
			tried = append(tried, fmt.Sprintf("%d: not a current member", holder.MemberID))
			continue
		}
		answer, err := askMaterialHolder(ctx, bundle, member, materialReplicaPath, holder.Digest, limit, func(body io.Reader, size int64) error {
			return take(holder.Digest, body, size)
		})
		if err == nil {
			return holder.Digest, tried, nil
		}
		if ctx.Err() != nil {
			return "", tried, ctx.Err()
		}
		answers = append(answers, answer)
		tried = append(tried, fmt.Sprintf("%d: %v", holder.MemberID, err))
	}
	return "", tried, materialFetchOutcome(answers, tried)
}

// askMaterialHolder asks member for digest on the holder route base and
// hands the body to take, and answers what the member's answer amounts to
// when take did not succeed (ADR 0148 decision 8): the route's refusal as
// materialHolderAnswerOf classifies it; a body that broke off or came short
// of the length the answer gave is no verdict; a whole body take refused
// (other bytes, too long, another package) is unreachable for this fetch.
func askMaterialHolder(ctx context.Context, bundle *enrollmentBundle, member store.ClusterTransportMember, base, digest string, limit int64, take func(body io.Reader, size int64) error) (materialHolderAnswer, error) {
	if member.EnrollmentOrigin == "" {
		return answerUnreachable, errors.New("the member has no material endpoint")
	}
	if guard := materialFetchGuardFrom(ctx); guard != nil {
		release, err := guard.AcquireHolder(ctx, member.ID)
		if err != nil {
			return answerUnreachable, err
		}
		defer release()
	}
	client, err := memberMaterialClient(bundle, member.EnrollmentOrigin, member.KeyFingerprint)
	if err != nil {
		return answerUnreachable, err
	}
	defer client.CloseIdleConnections()
	body, size, err := openRemoteMemberMaterial(ctx, client, member.EnrollmentOrigin, base, digest, member.ID, limit)
	if err != nil {
		return materialHolderAnswerOf(err), err
	}
	defer body.Close()
	reader := &materialBodyReader{r: body}
	err = take(reader, size)
	switch {
	case err == nil:
		return 0, nil
	case reader.brokeOff(size):
		return answerNoVerdict, err
	}
	return answerUnreachable, err
}

// readRemoteMaterialReplica reads a member's canonical copy of digest over
// its pinned enrollment listener and answers the bytes only when they are
// whole, at most limit long, and hash to digest.
func readRemoteMaterialReplica(ctx context.Context, client *http.Client, endpoint, digest string, expectedMemberID uint64, limit int64) ([]byte, error) {
	body, size, err := openRemoteMaterialReplica(ctx, client, endpoint, digest, expectedMemberID, limit)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	return readMaterialBody(body, digest, size, limit)
}

// readMaterialBody reads body whole, at most limit bytes, and answers it only
// when it is size long (unless size is -1) and hashes to digest.
func readMaterialBody(body io.Reader, digest string, size, limit int64) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read remote material bytes: %w", err)
	}
	sum := sha256.Sum256(raw)
	if int64(len(raw)) > limit || len(raw) == 0 || (size >= 0 && int64(len(raw)) != size) || hex.EncodeToString(sum[:]) != digest {
		return nil, errors.New("remote material bytes are missing or differ")
	}
	return raw, nil
}

// openRemoteMaterialReplica opens a member's canonical copy of digest over
// its pinned enrollment listener: the body, and its length (-1 when the
// answer gave none), refused when the answer says it is longer than limit.
// The reader checks the bytes against the digest.
func openRemoteMaterialReplica(ctx context.Context, client *http.Client, endpoint, digest string, expectedMemberID uint64, limit int64) (io.ReadCloser, int64, error) {
	return openRemoteMemberMaterial(ctx, client, endpoint, materialReplicaPath, digest, expectedMemberID, limit)
}

// openRemoteMemberMaterial is openRemoteMaterialReplica for the material
// route base: the canonical copies, or the catalog package archives.
func openRemoteMemberMaterial(ctx context.Context, client *http.Client, endpoint, base, digest string, expectedMemberID uint64, limit int64) (io.ReadCloser, int64, error) {
	if client == nil || !validMaterialDigest(digest) || expectedMemberID == 0 || limit <= 0 {
		return nil, 0, errors.New("remote material read requires a member, digest and limit")
	}
	origin, err := url.Parse(endpoint)
	if err != nil || origin.Scheme != "https" || origin.Host == "" || origin.User != nil || origin.RawQuery != "" || origin.ForceQuery || origin.Fragment != "" || origin.RawPath != "" || (origin.Path != "" && origin.Path != "/") {
		return nil, 0, errors.New("remote material read requires an exact HTTPS member origin")
	}
	transport, ok := client.Transport.(*http.Transport)
	if !ok || transport.TLSClientConfig == nil || transport.TLSClientConfig.VerifyConnection == nil {
		return nil, 0, errors.New("remote material read requires a pinned member TLS verifier")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(endpoint, "/")+base+"/"+digest, nil)
	if err != nil {
		return nil, 0, err
	}
	noRedirect := *client
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := noRedirect.Do(request)
	if err != nil {
		return nil, 0, err
	}
	refuse := func(err error) (io.ReadCloser, int64, error) {
		_ = response.Body.Close()
		return nil, 0, err
	}
	if response.TLS == nil || len(response.TLS.PeerCertificates) == 0 || (len(response.TLS.VerifiedChains) == 0 && !transport.TLSClientConfig.InsecureSkipVerify) {
		return refuse(errors.New("remote material peer identity was not verified"))
	}
	if response.StatusCode != http.StatusOK {
		return refuse(newMaterialHolderStatus(response, fmt.Sprintf("remote material read did not return the bytes: HTTP %d", response.StatusCode)))
	}
	if response.Header.Get("X-Gpuworks-Material-Member") != fmt.Sprint(expectedMemberID) {
		return refuse(errors.New("remote material read answered for another member"))
	}
	if response.ContentLength > limit {
		return refuse(fmt.Errorf("remote material is larger than %d bytes", limit))
	}
	return response.Body, response.ContentLength, nil
}
