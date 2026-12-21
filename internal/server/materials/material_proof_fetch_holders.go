//go:build linux && dqlite

package materials

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// HolderAnswer is what one holder's answer to a fetch amounts to
// (ADR 0148 decision 8).
type HolderAnswer int

const (
	// answerUnreachable: no connection, no handshake, a 403 without the
	// read code, or a whole body that is other bytes or too long.
	AnswerUnreachable HolderAnswer = iota
	// answerNotHeld: 404.
	AnswerNotHeld
	// answerForbidden: 403 MATERIAL_READ_FORBIDDEN.
	AnswerForbidden
	// AnswerNoVerdict: 503 whatever its label, 429, or a body that broke
	// off, timed out or came short of the known size.
	AnswerNoVerdict
)

// MaterialHolderAnswerOf classifies a holder's refusal before any body.
func MaterialHolderAnswerOf(err error) HolderAnswer {
	var status *ReceiverStatus
	if !errors.As(err, &status) {
		return AnswerUnreachable
	}
	switch {
	case status.status == http.StatusServiceUnavailable || status.status == http.StatusTooManyRequests:
		return AnswerNoVerdict
	case status.status == http.StatusForbidden && status.code == messages.ErrorMaterialReadForbidden:
		return AnswerForbidden
	case status.status == http.StatusNotFound:
		return AnswerNotHeld
	}
	return AnswerUnreachable
}

// materialBodyReader counts a holder's body and keeps the first error
// reading it that is not its end, so a body that broke off is told apart
// from a whole body of other bytes.
type materialBodyReader struct {
	r   io.Reader
	n   int64
	err error
	// eof says the body was read to its end.
	eof bool
}

func (b *materialBodyReader) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.n += int64(n)
	switch {
	case errors.Is(err, io.EOF):
		b.eof = true
	case err != nil && b.err == nil:
		b.err = err
	}
	return n, err
}

// brokeOff says the body broke off, or ended short of size (-1 for an
// unknown length): the holder gave no verdict.
func (b *materialBodyReader) brokeOff(size int64) bool {
	return b.err != nil || (b.eof && size >= 0 && b.n < size)
}

// MaterialFetchOutcome is the outcome of a fetch nothing served, from its
// holders' answers, in the order decision 8 gives: no verdict (a holder
// without one, or a refusal next to a not held), then a coded refusal,
// then not held.
func MaterialFetchOutcome(answers []HolderAnswer, tried []string) error {
	var noVerdict, forbidden, notHeld int
	for _, answer := range answers {
		switch answer {
		case AnswerNoVerdict:
			noVerdict++
		case AnswerForbidden:
			forbidden++
		case AnswerNotHeld:
			notHeld++
		}
	}
	asked := &materialHoldersAskedError{holders: len(answers), tried: tried}
	switch {
	case noVerdict > 0:
		return &memberdata.NoVerdictError{Answers: noVerdict, Tried: len(tried), Err: asked}
	case forbidden > 0 && notHeld > 0:
		return &memberdata.NoVerdictError{Answers: 1, Tried: len(tried), Err: asked}
	case forbidden > 0:
		return &memberdata.ReadForbiddenError{Refused: forbidden, Tried: len(tried), Err: asked}
	}
	return &NotHeldError{holders: len(answers), tried: tried}
}

// materialHoldersAskedError lists the holders a fetch with no verdict or
// refused by its holders asked and why each did not count. It is not
// ErrNotHeld: those outcomes are not a fetch no member could serve.
type materialHoldersAskedError struct {
	holders int
	tried   []string
}

func (e *materialHoldersAskedError) Error() string {
	return fmt.Sprintf("nothing served the material (holders %d; tried: %s)", e.holders, strings.Join(e.tried, "; "))
}

// fetch writes the bytes of digest into this member's canonical copies from
// the first holder that serves them, asking the source first and then the
// proof's other members that the replica index names (all of them when it
// cannot be read), never this member and never a member outside the
// proof's grant. It answers nil when one served, and otherwise the outcome
// of decision 8.
func (f *ProofFetch) fetch(digest string, size int64, source uint64) error {
	self := f.receiver.memberID
	order := []uint64{source}
	hints, err := f.st.MaterialHoldersWithPrefix(f.ctx, digest)
	if err == nil {
		for _, hint := range hints {
			if hint.Digest == digest {
				order = append(order, uint64(hint.MemberID))
			}
		}
	} else {
		for id := range f.members {
			order = append(order, id)
		}
		slices.Sort(order[1:])
	}
	var answers []HolderAnswer
	var tried []string
	asked := map[uint64]bool{self: true}
	for _, id := range order {
		member, live := f.members[id]
		if asked[id] || !live {
			continue
		}
		asked[id] = true
		if f.parent.Err() != nil {
			return f.parent.Err()
		}
		answer, err := f.ask(member, digest, size)
		if err == nil {
			return nil
		}
		if f.parent.Err() != nil {
			return f.parent.Err()
		}
		if f.ctx.Err() != nil {
			// The step's deadline: this holder and the rest gave no verdict.
			answer = AnswerNoVerdict
		}
		answers = append(answers, answer)
		tried = append(tried, fmt.Sprintf("%d: %v", id, err))
		if f.ctx.Err() != nil {
			break
		}
	}
	return MaterialFetchOutcome(answers, tried)
}

// ask reads digest from member into the receiver and answers what its
// answer amounts to when it did not serve.
func (f *ProofFetch) ask(member materialmodel.ClusterTransportMember, digest string, size int64) (HolderAnswer, error) {
	if member.EnrollmentOrigin == "" {
		return AnswerUnreachable, errors.New("the member has no material endpoint")
	}
	client, err := MemberMaterialClient(f.bundle, member.EnrollmentOrigin, member.KeyFingerprint)
	if err != nil {
		return AnswerUnreachable, err
	}
	defer client.CloseIdleConnections()
	body, length, err := openRemoteMaterialReplica(f.ctx, client, member.EnrollmentOrigin, digest, member.ID, size)
	if err != nil {
		return MaterialHolderAnswerOf(err), err
	}
	defer body.Close()
	if length >= 0 && length != size {
		return AnswerUnreachable, errors.New("the member answered with other bytes")
	}
	reader := &materialBodyReader{r: body}
	receipt, err := f.receiver.receive(f.ctx, digest, reader)
	switch {
	case err == nil && receipt.Bytes == size:
		return 0, nil
	case reader.err != nil || reader.n < size:
		// The body broke off, or came short of the size the pointer gives.
		if err == nil {
			err = errors.New("the member's answer came short")
		}
		return AnswerNoVerdict, err
	case err == nil:
		return AnswerUnreachable, errors.New("the member answered with other bytes")
	}
	return AnswerUnreachable, err
}
