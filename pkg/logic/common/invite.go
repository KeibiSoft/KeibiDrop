// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
//
// ABOUTME: One-sided invites: a link, a QR or a typed code that one
// ABOUTME: person makes and the other opens, with the answer riding the relay.

package common

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/seam"
	"github.com/KeibiSoft/KeibiDrop/pkg/crypto"
	"github.com/KeibiSoft/KeibiDrop/pkg/identity"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
)

func init() {
	// The invite routes are wired in this file, so the build says so.
	session.AdvertiseCap(session.CapInvite1)
}

// A link or its QR holds 16 random bytes and lives seven days. A typed code
// holds 5 bytes (two groups of four Crockford base32 characters), lives ten
// minutes and always prompts: 40 bits are too few to admit a device unseen.
const (
	InviteFormLink = "link"
	InviteFormCode = "code"

	inviteLinkTTL = 7 * 24 * time.Hour
	inviteCodeTTL = 10 * time.Minute

	inviteLinkSecretLen = 16
	inviteCodeSecretLen = 5

	// inviteMarker starts the fragment of an invite link: join.html#i=<secret>.
	inviteMarker = "i="
	// inviteLongPoll bounds one GET /invite/answer; the relay holds 25 s.
	inviteLongPoll = 40 * time.Second
	// inviteClosedBlob is what the inviter answers its own invite with to close
	// it on the relay: the relay takes one answer, so a friend who opens the
	// link or types the code after that is refused at once.
	inviteClosedBlob = "closed"
)

// User-facing sentences for the invite routes.
//
//nolint:staticcheck // ST1005: user-facing sentences, shown as is.
var (
	ErrInviteExpired   = errors.New("This invite has expired. Ask your friend for a new one.")
	ErrInviteUsed      = errors.New("This invite is closed: it was used, or your friend made a newer one. Ask them for a new one.")
	ErrInviteDelivered = errors.New("This invite was answered and the answer was already read.")
	ErrOwnCode         = errors.New("This is your own code. Send it to a friend, or open the one they sent you.")
	ErrNotAnInvite     = errors.New("This is not an invite. Paste the link or the code your friend sent.")
	ErrCodeUnknown     = errors.New("No invite matches this code. A code lasts ten minutes; check the characters or ask your friend for a new one.")
	ErrRelayNoInvites  = errors.New("This relay cannot make invite links yet. Send your friend your fingerprint instead.")
)

// inviteErrorMapper maps the invite routes' answers: 404 expired, 409 already
// used, 410 already delivered. RegisterErrorMapper reads 409 as a retry, which
// a used invite is not.
func inviteErrorMapper(statusCode int, err error) error {
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}
	switch statusCode {
	case http.StatusNotFound:
		return ErrInviteExpired
	case http.StatusConflict:
		return ErrInviteUsed
	case http.StatusGone:
		return ErrInviteDelivered
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge:
		return ErrInvalidPayload
	case http.StatusTooManyRequests:
		return ErrRateLimitHit
	case http.StatusServiceUnavailable:
		return ErrServerAtCapacity
	case http.StatusInternalServerError:
		return ErrServerError
	default:
		return fmt.Errorf("unexpected HTTP status %d", statusCode)
	}
}

// Invite is what InviteCreate hands a surface: the secret in each form it can
// be shown in. The UI renders the QR from Link.
type Invite struct {
	ID        string    `json:"id"`
	Form      string    `json:"form"`
	Secret    string    `json:"secret"`
	Code      string    `json:"code,omitempty"`
	Link      string    `json:"invite_link"`
	Web       string    `json:"web_link"`
	App       string    `json:"app_link"`
	QR        string    `json:"qr"`
	Trust     string    `json:"trust"`
	ExpiresAt time.Time `json:"expires_at"`
	// Note is who the invite is for, in the words of the person who made it
	// (InviteSetNote). It stays on this device.
	Note string `json:"note,omitempty"`
	// Replaced are the ids of the invites InviteCreate closed for this one.
	Replaced []string `json:"replaced,omitempty"`
}

// InviteOffer is what InviteJoin learned about the inviter for the Connect
// card. FullCode marks the two-sided flow: the other device must add this one's
// code before either connects.
type InviteOffer struct {
	Fingerprint string   `json:"fingerprint"`
	Name        string   `json:"name"`
	Kind        string   `json:"kind,omitempty"`
	SafetyWords string   `json:"safety_words"`
	Trust       string   `json:"trust"`
	Version     int      `json:"version"`
	Caps        []string `json:"caps,omitempty"`
	FullCode    bool     `json:"full_code,omitempty"`
}

// InviteAnswer is what InviteAwait learned about the device that answered.
// Auto reports that the connect started by itself (a device of mine over a
// link or a QR); otherwise a connect_request is waiting for AcceptRequest.
type InviteAnswer struct {
	Fingerprint string `json:"fingerprint"`
	Name        string `json:"name"`
	Kind        string `json:"kind,omitempty"`
	SafetyWords string `json:"safety_words"`
	Trust       string `json:"trust"`
	Form        string `json:"form"`
	Auto        bool   `json:"auto"`
}

// inviteBlob is the plaintext both directions carry under the invite key. The
// receiver refuses keys that do not hash to the fingerprint, the code the
// handshake verifies.
type inviteBlob struct {
	Fingerprint string            `json:"fingerprint"`
	PublicKeys  map[string]string `json:"public_keys"`
	Name        string            `json:"name,omitempty"`
	Kind        string            `json:"kind,omitempty"`
	Caps        []string          `json:"caps,omitempty"`
	Version     int               `json:"version"`
	Trust       string            `json:"trust,omitempty"`
	Form        string            `json:"form,omitempty"`
	Nonce       string            `json:"nonce"`
}

// inviteState is one invite this device created or joined. Under kd.mu.
type inviteState struct {
	id        string
	key       []byte
	form      string
	trust     string
	blob      string // the ciphertext posted, re-posted as is on a lost response
	expiresAt time.Time
	note      string // Invite.Note
	// in is the secret in its input form (a link secret or a typed code):
	// what the invites file keeps, and what the links are rebuilt from.
	in PeerInput
	// joined: the inviter's side as read by InviteJoin.
	joined bool
	peer   inviteBlob
}

// The invites file keeps this device's open invites across a restart, sealed
// like the address book under its own label. The relay id and the blob key
// derive from the secret. Joined invites are not kept.
const (
	invitesFile      = "invites.enc"
	invitesFileLabel = "keibidrop-invites-file-v1"
)

// inviteRecord is one invite in the invites file.
type inviteRecord struct {
	Kind      string    `json:"kind"`   // PeerInputLink or PeerInputTyped
	Secret    string    `json:"secret"` // the link secret, or the typed code without its dash
	Trust     string    `json:"trust"`
	ExpiresAt time.Time `json:"expires_at"`
	Note      string    `json:"note,omitempty"`
}

// PeerInput kinds, from ParsePeerInput.
const (
	PeerInputUnknown  = ""
	PeerInputFullCode = "code"        // an 86-character peer code, bare or in a join link
	PeerInputLink     = "invite-link" // an invite secret, bare or behind #i= in a link
	PeerInputTyped    = "invite-code" // an 8-character typed code, K7F3-Q9ZD
)

// PeerInput is what a pasted or scanned string turned out to be.
type PeerInput struct {
	Kind  string
	Value string // the full code, the link secret, or the typed code without its dash
}

var (
	linkSecretRe = regexp.MustCompile(`^[A-Za-z0-9_-]{22}$`)
	typedCodeRe  = regexp.MustCompile(`^[0-9A-Za-z]{4}-?[0-9A-Za-z]{4}$`)
)

// ParsePeerInput tells a full code, an invite link and a typed code apart. An
// invite is "#i=<secret>" in any link base, the bare 22-character secret, or
// the typed code with or without its dash.
func ParsePeerInput(s string) PeerInput {
	s = strings.TrimPrefix(inviteFragment(s), inviteMarker)
	switch {
	case identity.ValidateCode(s) == nil:
		return PeerInput{Kind: PeerInputFullCode, Value: s}
	case linkSecretRe.MatchString(s):
		if _, err := base64.RawURLEncoding.Strict().DecodeString(s); err == nil {
			return PeerInput{Kind: PeerInputLink, Value: s}
		}
	case typedCodeRe.MatchString(s):
		if _, err := decodeTypedCode(s); err == nil {
			return PeerInput{Kind: PeerInputTyped, Value: strings.ToUpper(strings.ReplaceAll(s, "-", ""))}
		}
	}
	return PeerInput{}
}

// InviteLinkFor builds the three links of an invite secret: #i=<secret> on
// the join page, the web peer and the app scheme, as InviteLinksFor does for
// a full code.
func InviteLinkFor(secret string) InviteLinks {
	frag := inviteMarker + secret
	return InviteLinks{
		Code: secret,
		Page: InviteLink(frag, ""),
		Web:  InviteLink(frag, InviteWebBase),
		App:  InviteLink(frag, InviteSchemeBase),
	}
}

// Crockford base32: no I, L, O or U, so a code read over a call is not
// misheard. Decoding maps the look-alikes back.
const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

func encodeTypedCode(secret []byte) string {
	if len(secret) != inviteCodeSecretLen {
		return ""
	}
	var bits uint64
	for _, b := range secret {
		bits = bits<<8 | uint64(b)
	}
	out := make([]byte, 8)
	for i := 7; i >= 0; i-- {
		out[i] = crockford[bits&31]
		bits >>= 5
	}
	return string(out)
}

func decodeTypedCode(s string) ([]byte, error) {
	s = strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(s), "-", ""))
	if len(s) != 8 {
		return nil, ErrNotAnInvite
	}
	var bits uint64
	for _, c := range []byte(s) {
		switch c {
		case 'I', 'L':
			c = '1'
		case 'O':
			c = '0'
		}
		v := strings.IndexByte(crockford, c)
		if v < 0 {
			return nil, ErrNotAnInvite
		}
		bits = bits<<5 | uint64(v)
	}
	out := make([]byte, inviteCodeSecretLen)
	for i := inviteCodeSecretLen - 1; i >= 0; i-- {
		out[i] = byte(bits & 0xff)
		bits >>= 8
	}
	return out, nil
}

// DisplayTypedCode shows a typed code as two groups of four.
func DisplayTypedCode(code string) string {
	code = strings.ToUpper(strings.ReplaceAll(code, "-", ""))
	if len(code) != 8 {
		return code
	}
	return code[:4] + "-" + code[4:]
}

// inviteSecretBytes is the input DeriveInviteKeys takes for a secret in
// either form, with the form in front so a link secret and a typed code can
// never name the same relay id.
func inviteSecretBytes(in PeerInput) ([]byte, error) {
	switch in.Kind {
	case PeerInputLink:
		raw, err := base64.RawURLEncoding.Strict().DecodeString(in.Value)
		if err != nil || len(raw) != inviteLinkSecretLen {
			return nil, ErrNotAnInvite
		}
		return append([]byte("link:"), raw...), nil
	case PeerInputTyped:
		raw, err := decodeTypedCode(in.Value)
		if err != nil {
			return nil, err
		}
		return append([]byte("code:"), raw...), nil
	}
	return nil, ErrNotAnInvite
}

// InviteKeysFor returns the relay id and the blob key behind an invite secret
// in any form ParsePeerInput reads (a link, a bare secret, a typed code), for
// a test or a tool that speaks to the relay on its own.
func InviteKeysFor(secretOrLink string) (id, key []byte, err error) {
	ikm, err := inviteSecretBytes(ParsePeerInput(secretOrLink))
	if err != nil {
		return nil, nil, err
	}
	return crypto.DeriveInviteKeys(ikm)
}

// IsOwnCode reports whether s carries this device's own code, in any form
// NormalizePeerCode accepts.
func (kd *KeibiDrop) IsOwnCode(s string) bool {
	kd.mu.Lock()
	sess := kd.session
	kd.mu.Unlock()
	if sess == nil {
		return false
	}
	return NormalizePeerCode(s) == sess.OwnFingerprint
}

// ownInviteBlob is this device's half of an exchange: its code, keys, name,
// kind, caps and version, as the registration carries them.
func (kd *KeibiDrop) ownInviteBlob(trust, form string) (inviteBlob, error) {
	kd.mu.Lock()
	sess := kd.session
	kd.mu.Unlock()
	if sess == nil || sess.OwnKeys == nil {
		return inviteBlob{}, ErrNilPointer
	}
	pk, err := sess.OwnKeys.ExportPubKeysAsMap()
	if err != nil {
		return inviteBlob{}, fmt.Errorf("export own keys: %w", err)
	}
	nonce, err := crypto.RandomBytes(16)
	if err != nil {
		return inviteBlob{}, err
	}
	return inviteBlob{
		Fingerprint: sess.OwnFingerprint,
		PublicKeys:  pk,
		Name:        kd.Name(),
		Kind:        kd.Kind(),
		Caps:        session.OwnCaps(),
		Version:     session.ProtocolVersion,
		Trust:       trust,
		Form:        form,
		Nonce:       base64.RawURLEncoding.EncodeToString(nonce),
	}, nil
}

// sealInviteBlob encrypts a blob under the invite key, base64url for the wire.
func sealInviteBlob(key []byte, b inviteBlob) (string, error) {
	plain, err := json.Marshal(b)
	if err != nil {
		return "", err
	}
	ct, err := crypto.Encrypt(key, plain)
	if err != nil {
		return "", fmt.Errorf("encrypt invite: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(ct), nil
}

// openInviteBlob decrypts a blob and verifies that its keys hash to its code
// (ErrFingerprintMismatch otherwise). The name and kind come back cleaned.
func openInviteBlob(key []byte, blob string) (inviteBlob, error) {
	ct, err := base64.RawURLEncoding.DecodeString(blob)
	if err != nil {
		return inviteBlob{}, ErrInvalidPayload
	}
	plain, err := crypto.Decrypt(key, ct)
	if err != nil {
		return inviteBlob{}, fmt.Errorf("open invite: %w", err)
	}
	var b inviteBlob
	if err := json.Unmarshal(plain, &b); err != nil {
		return inviteBlob{}, ErrInvalidPayload
	}
	if err := identity.ValidateCode(b.Fingerprint); err != nil {
		return inviteBlob{}, ErrInvalidPayload
	}
	raw := make(map[string][]byte, len(b.PublicKeys))
	for k, v := range b.PublicKeys {
		d, err := base64.RawURLEncoding.DecodeString(v)
		if err != nil {
			return inviteBlob{}, ErrInvalidPayload
		}
		raw[k] = d
	}
	keys, err := crypto.ParsePeerKeys(raw)
	if err != nil {
		return inviteBlob{}, ErrInvalidPayload
	}
	if err := keys.Validate(); err != nil {
		return inviteBlob{}, ErrInvalidPayload
	}
	computed, err := keys.Fingerprint()
	if err != nil {
		return inviteBlob{}, ErrInvalidPayload
	}
	if subtle.ConstantTimeCompare([]byte(computed), []byte(b.Fingerprint)) != 1 {
		return inviteBlob{}, ErrFingerprintMismatch
	}
	b.Name = session.CleanPeerName(b.Name)
	b.Kind = session.CleanPeerKind(b.Kind)
	if !identity.ValidTrust(b.Trust) {
		b.Trust = identity.TrustFriend
	}
	return b, nil
}

// invitePath joins an invite route onto the relay.
func (kd *KeibiDrop) invitePath(sub string) (string, error) {
	if kd.RelayEndoint == nil {
		return "", fmt.Errorf("no relay configured")
	}
	u, err := kd.relayURL(sub)
	if err != nil {
		return "", err
	}
	return u.String(), nil
}

// inviteRequest sends one request to an invite route and maps its status.
// A nil body is a GET. The caller reads and closes the response on nil error.
func (kd *KeibiDrop) inviteRequest(ctx context.Context, client *http.Client, method, sub, bearer string, body any) (*http.Response, error) {
	u, err := kd.invitePath(sub)
	if err != nil {
		return nil, err
	}
	var payload io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		payload = strings.NewReader(string(raw))
	}
	req, err := http.NewRequestWithContext(ctx, method, u, payload)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, inviteErrorMapper(0, err)
	}
	if resp.StatusCode >= 400 {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return nil, inviteErrorMapper(resp.StatusCode, nil)
	}
	return resp, nil
}

// inviteRetryPause is the wait after the relay refused a request as one too many
// from this address: it takes ten at once, then one every two seconds.
var inviteRetryPause = seam.New(3 * time.Second)

// inviteCall is inviteRequest for one that has to get through: while the relay
// refuses it as one too many, it asks again as long as limit lasts. It returns
// the body. Two people in one home share an address, and the friend's answer was
// dropped for good when it was the eleventh request of that address (2026-12-30).
func (kd *KeibiDrop) inviteCall(ctx context.Context, limit time.Duration, method, sub, id string, body any) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var refused error
	for {
		resp, err := kd.inviteRequest(ctx, kd.relayClient, method, sub, id, body)
		if err == nil {
			defer resp.Body.Close()
			return io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		}
		if errors.Is(err, ErrRateLimitHit) || errors.Is(err, ErrServerAtCapacity) {
			refused = err
			if sleepCtx(ctx, inviteRetryPause.Load()) {
				continue
			}
		}
		if refused != nil && ctx.Err() != nil {
			return nil, refused // the reason, also when the time ran out in a try
		}
		return nil, err
	}
}

// readBlob reads a {"blob": ...} answer and closes the body.
func readBlob(resp *http.Response) (string, error) {
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return "", ErrInvalidResponse
	}
	return blobIn(raw)
}

func blobIn(raw []byte) (string, error) {
	var out struct {
		Blob string `json:"blob"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.Blob == "" {
		return "", ErrInvalidResponse
	}
	return out.Blob, nil
}

// InviteCreate makes an invite in form for a device trusted at trust
// (TrustMine, TrustFriend, else the usage default) and posts its blob to the
// relay. It needs a persistent identity and a relay. A device has one open
// invite: the ones before it are closed, here and for the friend
// (closeInvitesExcept), and Replaced names them.
func (kd *KeibiDrop) InviteCreate(form, trust string) (*Invite, error) {
	if kd.Incognito || kd.Identity == nil {
		return nil, ErrNoIdentity
	}
	if kd.RelayEndoint == nil || kd.relayClient == nil {
		return nil, fmt.Errorf("no relay configured")
	}
	form = strings.ToLower(strings.TrimSpace(form))
	if form == "" || form == "qr" {
		form = InviteFormLink
	}
	if form != InviteFormLink && form != InviteFormCode {
		return nil, fmt.Errorf("unknown invite form %q: use link or code", form)
	}
	if !identity.ValidTrust(trust) {
		trust = kd.DefaultTrust()
	}
	logger := kd.logger.With("method", "invite-create", "form", form, "trust", trust)

	secretLen, ttl := inviteLinkSecretLen, inviteLinkTTL
	if form == InviteFormCode {
		secretLen, ttl = inviteCodeSecretLen, inviteCodeTTL
	}
	// Two tries: a relay id in use (409) is a collision this device cannot
	// see, and a second secret settles it.
	for attempt := 0; attempt < 2; attempt++ {
		secret, err := crypto.RandomBytes(secretLen)
		if err != nil {
			return nil, err
		}
		in := PeerInput{Kind: PeerInputLink, Value: base64.RawURLEncoding.EncodeToString(secret)}
		if form == InviteFormCode {
			in = PeerInput{Kind: PeerInputTyped, Value: encodeTypedCode(secret)}
		}
		st, err := inviteStateFrom(inviteRecord{Kind: in.Kind, Secret: in.Value, Trust: trust, ExpiresAt: time.Now().Add(ttl)})
		if err != nil {
			return nil, err
		}
		inv := inviteFromState(st)

		own, err := kd.ownInviteBlob(trust, form)
		if err != nil {
			return nil, err
		}
		blob, err := sealInviteBlob(st.key, own)
		if err != nil {
			return nil, err
		}
		_, err = kd.inviteCall(context.Background(), 15*time.Second, http.MethodPost, "invite", st.id,
			map[string]any{"blob": blob, "ttl_s": int(ttl.Seconds())})
		if errors.Is(err, ErrInviteUsed) && attempt == 0 {
			logger.Info("Relay id in use, drawing another secret")
			continue
		}
		if errors.Is(err, ErrInviteExpired) {
			// No invite exists before the create, so its 404 is a relay
			// without the invite routes, one older than 0.6.0.
			err = ErrRelayNoInvites
		}
		if err != nil {
			logger.Error("Failed to post the invite", "error", err)
			return nil, err
		}

		st.blob = blob
		kd.mu.Lock()
		if kd.invites == nil {
			kd.invites = make(map[string]*inviteState)
		}
		kd.invites[st.id] = st
		kd.mu.Unlock()
		kd.wakeInviteAwait()
		inv.Replaced = kd.closeInvitesExcept(st.id)
		kd.saveInvites()
		logger.Info("Invite posted", "expires", inv.ExpiresAt.Format(time.RFC3339), "replaced", len(inv.Replaced))
		return &inv, nil
	}
	return nil, ErrInviteUsed
}

// InviteCancel closes an invite this device created: nothing answers it here
// any more, and the relay is told in the background, so a friend who still has
// the link or the code hears that it is closed.
func (kd *KeibiDrop) InviteCancel(id string) {
	kd.mu.Lock()
	st := kd.invites[id]
	kd.mu.Unlock()
	kd.dropInvite(id)
	if st == nil || st.joined {
		return
	}
	go func() {
		if err := kd.closeInviteOnRelay(id); err != nil {
			kd.logger.Info("A cancelled invite stays on the relay until it expires", "method", "invite-cancel", "error", err)
		}
	}()
}

// dropInvite forgets an invite here and leaves the relay alone: it was
// answered or it expired.
func (kd *KeibiDrop) dropInvite(id string) {
	kd.mu.Lock()
	_, held := kd.invites[id]
	delete(kd.invites, id)
	kd.mu.Unlock()
	if held {
		kd.saveInvites()
	}
}

// closeInvitesExcept closes every open invite of this device but keep and
// returns the ids it closed. One that has an answer stays: its poll is about to
// bring that friend. One the relay could not be told about stays as well, and
// still works.
func (kd *KeibiDrop) closeInvitesExcept(keep string) []string {
	var closed []string
	for _, id := range kd.OpenInvites() {
		if id == keep {
			continue
		}
		switch err := kd.closeInviteOnRelay(id); {
		case err == nil:
			closed = append(closed, id)
			kd.dropInvite(id)
		case errors.Is(err, ErrInviteExpired), errors.Is(err, ErrInviteDelivered):
			kd.dropInvite(id)
		case errors.Is(err, ErrInviteUsed):
			kd.logger.Info("An older invite has an answer, so it stays open", "method", "invite-create")
		default:
			kd.logger.Warn("An older invite could not be closed, so it stays open", "method", "invite-create", "error", err)
		}
	}
	return closed
}

// closeInviteOnRelay uses up the one answer the relay takes for an invite.
func (kd *KeibiDrop) closeInviteOnRelay(id string) error {
	_, err := kd.inviteCall(context.Background(), 5*time.Second, http.MethodPost, "invite/answer", id, map[string]any{"blob": inviteClosedBlob})
	return err
}

// InviteSetNote keeps who an open invite is for. Neither the relay nor the
// friend sees it.
func (kd *KeibiDrop) InviteSetNote(id, note string) error {
	kd.mu.Lock()
	st := kd.invites[id]
	if st == nil || st.joined {
		kd.mu.Unlock()
		return fmt.Errorf("no open invite with this id")
	}
	st.note = session.CleanPeerName(note)
	kd.mu.Unlock()
	kd.saveInvites()
	return nil
}

// OpenInvites returns the ids of the invites this device created and still
// waits on, expired ones dropped.
func (kd *KeibiDrop) OpenInvites() []string {
	kd.mu.Lock()
	out := make([]string, 0, len(kd.invites))
	expired := 0
	for id, st := range kd.invites {
		if st.joined {
			continue
		}
		if time.Now().After(st.expiresAt) {
			delete(kd.invites, id)
			expired++
			continue
		}
		out = append(out, id)
	}
	kd.mu.Unlock()
	if expired > 0 {
		kd.saveInvites()
	}
	return out
}

// OpenInviteList returns the open invites this device created, the first to
// expire in front, so a surface can show one again after a restart.
func (kd *KeibiDrop) OpenInviteList() []Invite {
	kd.OpenInvites() // drops the expired ones
	kd.mu.Lock()
	out := make([]Invite, 0, len(kd.invites))
	for _, st := range kd.invites {
		if st.joined || st.in.Kind == "" {
			continue
		}
		out = append(out, inviteFromState(st))
	}
	kd.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].ExpiresAt.Before(out[j].ExpiresAt) })
	return out
}

// inviteStateFrom rebuilds an invite from its record: the relay id and the
// blob key from the secret, the form from the kind. A record that does not
// decode is refused; an unknown trust reads as a friend.
func inviteStateFrom(r inviteRecord) (*inviteState, error) {
	in := PeerInput{Kind: r.Kind, Value: r.Secret}
	ikm, err := inviteSecretBytes(in)
	if err != nil {
		return nil, err
	}
	id, key, err := crypto.DeriveInviteKeys(ikm)
	if err != nil {
		return nil, err
	}
	form := InviteFormLink
	if in.Kind == PeerInputTyped {
		form = InviteFormCode
	}
	trust := r.Trust
	if !identity.ValidTrust(trust) {
		trust = identity.TrustFriend
	}
	return &inviteState{id: base64.RawURLEncoding.EncodeToString(id), key: key, form: form, trust: trust, expiresAt: r.ExpiresAt, note: r.Note, in: in}, nil
}

// inviteFromState is the invite as a surface shows it: the typed code in its
// display form, or the secret with its three links (the QR is the page link).
func inviteFromState(st *inviteState) Invite {
	inv := Invite{ID: st.id, Form: st.form, Trust: st.trust, ExpiresAt: st.expiresAt, Note: st.note}
	if st.form == InviteFormCode {
		inv.Code = DisplayTypedCode(st.in.Value)
		inv.Secret = inv.Code
		return inv
	}
	inv.Secret = st.in.Value
	links := InviteLinkFor(inv.Secret)
	inv.Link, inv.Web, inv.App, inv.QR = links.Page, links.Web, links.App, links.Page
	return inv
}

// saveInvites writes the open invites to the invites file, or removes the file
// when none is left. Lock order: invitesFileMu, then mu. An error is logged:
// the invite still works for this run.
func (kd *KeibiDrop) saveInvites() {
	dir, src := kd.identityConfig, kd.identitySrc
	if dir == "" || src == nil {
		return
	}
	kd.invitesFileMu.Lock()
	defer kd.invitesFileMu.Unlock()
	kd.mu.Lock()
	recs := make([]inviteRecord, 0, len(kd.invites))
	for _, st := range kd.invites {
		if st.joined || st.in.Kind == "" || time.Now().After(st.expiresAt) {
			continue
		}
		recs = append(recs, inviteRecord{Kind: st.in.Kind, Secret: st.in.Value, Trust: st.trust, ExpiresAt: st.expiresAt, Note: st.note})
	}
	kd.mu.Unlock()
	logger := kd.logger.With("method", "invites-file")
	if len(recs) == 0 {
		if err := os.Remove(filepath.Join(dir, invitesFile)); err != nil && !os.IsNotExist(err) {
			logger.Warn("Invites file not removed", "error", err)
		}
		return
	}
	// G117: the record holds the secret by name on purpose; WriteSealedFile
	// encrypts it under the identity's master key before it reaches disk.
	data, err := json.Marshal(recs) // #nosec G117
	if err != nil {
		logger.Warn("Open invites not saved", "error", err)
		return
	}
	if err := identity.WriteSealedFile(dir, invitesFile, invitesFileLabel, src, data); err != nil {
		logger.Warn("Open invites not saved", "error", err)
	}
}

// loadInvites rebuilds each invite in the file from its secret and drops the
// expired ones. A file that does not open is logged and left alone.
func (kd *KeibiDrop) loadInvites() {
	dir, src := kd.identityConfig, kd.identitySrc
	if dir == "" || src == nil {
		return
	}
	logger := kd.logger.With("method", "invites-file")
	data, err := identity.ReadSealedFile(dir, invitesFile, invitesFileLabel, src)
	if err != nil {
		if !os.IsNotExist(err) {
			logger.Warn("Open invites not read", "error", err)
		}
		return
	}
	var recs []inviteRecord
	if err := json.Unmarshal(data, &recs); err != nil {
		logger.Warn("Open invites not read", "error", err)
		return
	}
	loaded, dropped := 0, 0
	kd.mu.Lock()
	if kd.invites == nil {
		kd.invites = make(map[string]*inviteState)
	}
	for _, r := range recs {
		if time.Now().After(r.ExpiresAt) {
			dropped++
			continue
		}
		st, err := inviteStateFrom(r)
		if err != nil {
			dropped++
			continue
		}
		if _, held := kd.invites[st.id]; held {
			continue
		}
		kd.invites[st.id] = st
		loaded++
	}
	kd.mu.Unlock()
	if dropped > 0 {
		kd.saveInvites()
	}
	if loaded > 0 {
		logger.Info("Open invites restored", "count", loaded, "dropped", dropped)
	}
}

// InviteAwait long-polls the relay for an answer to any open invite, one made
// during the wait included, and checks the device's keys against its code. A
// device of mine over a link connects at once; anything else raises a
// connect_request. Any other open invite stays open.
func (kd *KeibiDrop) InviteAwait(ctx context.Context) (*InviteAnswer, error) {
	if len(kd.OpenInvites()) == 0 {
		return nil, fmt.Errorf("no invite is waiting: call InviteCreate first")
	}
	logger := kd.logger.With("method", "invite-await")
	parent := kd.parentCtx
	if parent == nil {
		parent = context.Background()
	}
	var lastErr error
	for {
		ids := kd.OpenInvites()
		if len(ids) == 0 {
			if lastErr == nil {
				lastErr = ErrInviteExpired
			}
			return nil, lastErr
		}
		id, p, ended := kd.takeInvitePoll(parent, ids)
		if p == nil {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-ended:
			}
			continue
		}
		if p.err != nil {
			if errors.Is(p.err, context.Canceled) {
				return nil, p.err // the engine stops: the invite stays for the next run
			}
			// An invite that expired or was consumed ends; the others go on.
			lastErr = p.err
			kd.dropInvite(id)
			continue
		}
		if p.blob == inviteClosedBlob {
			// This device closed it (closeInviteOnRelay): nobody answered.
			kd.dropInvite(id)
			continue
		}
		kd.mu.Lock()
		st := kd.invites[id]
		kd.mu.Unlock()
		if st == nil {
			continue
		}
		peer, err := openInviteBlob(st.key, p.blob)
		if err != nil {
			logger.Warn("Answer refused", "error", err)
			kd.dropInvite(id)
			return nil, err
		}
		kd.dropInvite(id)
		if peer.Fingerprint == kd.Identity.Fingerprint {
			return nil, ErrOwnCode
		}
		return kd.answerArrived(st, peer)
	}
}

// invitePoll is the long poll for one invite's answer. It outlives the
// InviteAwait that started it: a poll cut off mid-read can lose an answer the
// relay already handed out. Under kd.mu.
type invitePoll struct {
	done bool
	blob string
	err  error
}

// errInviteClosed ends the poll of an invite cancelled here.
var errInviteClosed = errors.New("invite closed")

// takeInvitePoll starts a poll for each open invite without one and returns a
// poll that ended, or nil and the channel that says when one ends.
func (kd *KeibiDrop) takeInvitePoll(parent context.Context, ids []string) (string, *invitePoll, <-chan struct{}) {
	kd.mu.Lock()
	defer kd.mu.Unlock()
	if kd.invitePolls == nil {
		kd.invitePolls = make(map[string]*invitePoll)
	}
	ended := kd.inviteWakeLocked()
	for _, id := range ids {
		p := kd.invitePolls[id]
		switch {
		case p == nil:
			p = &invitePoll{}
			kd.invitePolls[id] = p
			go kd.runInvitePoll(parent, id, p, ended)
		case p.done:
			delete(kd.invitePolls, id)
			return id, p, nil
		}
	}
	return "", nil, ended
}

// inviteWakeLocked is the channel InviteAwait waits on, made on first use so
// that a wake before the first wait is kept. Under kd.mu.
func (kd *KeibiDrop) inviteWakeLocked() chan struct{} {
	if kd.invitePollEnded == nil {
		kd.invitePollEnded = make(chan struct{}, 1)
	}
	return kd.invitePollEnded
}

// wakeInviteAwait makes a running InviteAwait look at the open invites again.
// It starts a poll for each, and one made during the wait had none: its answer
// stayed on the relay until an older invite ended (2026-12-29).
func (kd *KeibiDrop) wakeInviteAwait() {
	kd.mu.Lock()
	wake := kd.inviteWakeLocked()
	kd.mu.Unlock()
	select {
	case wake <- struct{}{}:
	default:
	}
}

// runInvitePoll polls for id's answer until the answer, an end state, the
// engine's shutdown or parent.
func (kd *KeibiDrop) runInvitePoll(parent context.Context, id string, p *invitePoll, ended chan struct{}) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	go func() {
		select {
		case <-kd.shutdown:
			cancel()
		case <-ctx.Done():
		}
	}()
	blob, err := kd.pollInviteAnswer(ctx, id)
	kd.mu.Lock()
	p.done, p.blob, p.err = true, blob, err
	if _, open := kd.invites[id]; !open && kd.invitePolls[id] == p {
		delete(kd.invitePolls, id) // cancelled here: nobody takes it
	}
	kd.mu.Unlock()
	select {
	case ended <- struct{}{}:
	default:
	}
}

// pollInviteAnswer long-polls GET /invite/answer for one invite until an
// answer, an end state (expired, delivered) or ctx. 204 means not yet.
func (kd *KeibiDrop) pollInviteAnswer(ctx context.Context, id string) (string, error) {
	client := &http.Client{Timeout: inviteLongPoll}
	for {
		kd.mu.Lock()
		_, open := kd.invites[id]
		kd.mu.Unlock()
		if !open {
			return "", errInviteClosed
		}
		resp, err := kd.inviteRequest(ctx, client, http.MethodGet, "invite/answer", id, nil)
		switch {
		case err == nil:
			if resp.StatusCode == http.StatusNoContent {
				_ = resp.Body.Close()
				continue
			}
			return readBlob(resp)
		case ctx.Err() != nil:
			return "", ctx.Err()
		case errors.Is(err, ErrInviteExpired), errors.Is(err, ErrInviteDelivered), errors.Is(err, ErrInviteUsed):
			return "", err
		case errors.Is(err, ErrRateLimitHit):
			if !sleepCtx(ctx, inviteRetryPause.Load()) {
				return "", ctx.Err()
			}
		default:
			if !sleepCtx(ctx, 5*time.Second) {
				return "", ctx.Err()
			}
		}
	}
}

// answerArrived applies the invite's trust to the device that answered.
func (kd *KeibiDrop) answerArrived(st *inviteState, peer inviteBlob) (*InviteAnswer, error) {
	kd.mu.Lock()
	trust, form := st.trust, st.form
	kd.mu.Unlock()
	ans := &InviteAnswer{
		Fingerprint: peer.Fingerprint, Name: peer.Name, Kind: peer.Kind,
		SafetyWords: SafetyWordsString(peer.Fingerprint), Trust: trust, Form: form,
	}
	name := peer.Name
	if name == "" {
		name = ans.SafetyWords
	}
	pair := func() error {
		if err := kd.saveContact(peer.Fingerprint, "", peer.Name, peer.Kind, trust); err != nil {
			return err
		}
		return kd.connectToContactNoKnock(peer.Fingerprint)
	}
	// A device of mine over a link or a QR needs no prompt, unless this device
	// is busy with someone else. A typed code always prompts.
	noPrompt := trust == identity.TrustMine && form == InviteFormLink
	busy := kd.engagedWithOther(peer.Fingerprint)
	if noPrompt && !busy {
		ans.Auto = true
		kd.logger.Info("Invite answered by a device of mine; connecting", "method", "invite-await", "peer", identity.ShortCode(peer.Fingerprint))
		go func() {
			if err := pair(); err != nil {
				kd.logger.Warn("Pairing after the invite failed", "method", "invite-await", "error", err)
				kd.emitEvent("connect_status:" + err.Error())
			}
		}()
		return ans, nil
	}
	r := newPendingRequest(peer.Fingerprint, name, peer.Kind, IntentConnect, requestFromInvite)
	r.run = pair
	if busy {
		// The device that answered hears busy and stops waiting, so the
		// card's accept knocks it again. Where no prompt is owed, it is
		// saved now and either side connects later from the contacts.
		kd.sendBusy(peer.Fingerprint)
		if noPrompt {
			if err := kd.saveContact(peer.Fingerprint, "", peer.Name, peer.Kind, trust); err != nil {
				kd.logger.Warn("Contact not saved", "method", "invite-await", "error", err)
			}
		}
		r.run = func() error {
			if err := kd.saveContact(peer.Fingerprint, "", peer.Name, peer.Kind, trust); err != nil {
				return err
			}
			return kd.ConnectToContact(peer.Fingerprint)
		}
	}
	kd.raiseRequest(r)
	return ans, nil
}

// InviteJoin opens an invite link, a scanned QR, a typed code or a full code.
// For an invite it fetches and verifies the inviter's blob and returns the card
// to show. Connect is AcceptRequest(offer.Fingerprint).
func (kd *KeibiDrop) InviteJoin(secretOrLink string) (*InviteOffer, error) {
	in := ParsePeerInput(secretOrLink)
	switch in.Kind {
	case PeerInputFullCode:
		if kd.IsOwnCode(in.Value) {
			return nil, ErrOwnCode
		}
		if err := kd.AddPeerFingerprint(in.Value); err != nil {
			return nil, err
		}
		return &InviteOffer{Fingerprint: in.Value, Name: kd.peerDisplayName(in.Value), SafetyWords: SafetyWordsString(in.Value), Trust: kd.DefaultTrust(), FullCode: true}, nil
	case PeerInputLink, PeerInputTyped:
	default:
		return nil, ErrNotAnInvite
	}
	if kd.Incognito || kd.Identity == nil {
		return nil, ErrNoIdentity
	}
	if kd.RelayEndoint == nil || kd.relayClient == nil {
		return nil, fmt.Errorf("no relay configured")
	}
	logger := kd.logger.With("method", "invite-join", "kind", in.Kind)
	ikm, err := inviteSecretBytes(in)
	if err != nil {
		return nil, err
	}
	id, key, err := crypto.DeriveInviteKeys(ikm)
	if err != nil {
		return nil, err
	}
	bearer := base64.RawURLEncoding.EncodeToString(id)

	raw, err := kd.inviteCall(context.Background(), 15*time.Second, http.MethodGet, "invite", bearer, nil)
	if err != nil {
		logger.Warn("Invite not fetched", "error", err)
		if in.Kind == PeerInputTyped && errors.Is(err, ErrInviteExpired) {
			// The relay answers the same 404 for a code that expired and for
			// one that never existed, and a typed code is where a typo lives.
			return nil, ErrCodeUnknown
		}
		return nil, err
	}
	blob, err := blobIn(raw)
	if err != nil {
		return nil, err
	}
	peer, err := openInviteBlob(key, blob)
	if err != nil {
		logger.Warn("Invite refused", "error", err)
		return nil, err
	}
	if peer.Fingerprint == kd.Identity.Fingerprint {
		return nil, ErrOwnCode
	}
	form := peer.Form
	if form == "" {
		form = in.Kind
	}
	// The invite only asks for a trust level: the person here decides it.
	st := &inviteState{id: bearer, key: key, form: form, trust: identity.TrustFriend, joined: true, peer: peer, expiresAt: time.Now().Add(inviteLinkTTL)}
	kd.mu.Lock()
	if kd.invites == nil {
		kd.invites = make(map[string]*inviteState)
	}
	kd.invites[bearer] = st
	kd.mu.Unlock()

	offer := &InviteOffer{
		Fingerprint: peer.Fingerprint, Name: peer.Name, Kind: peer.Kind,
		SafetyWords: SafetyWordsString(peer.Fingerprint), Trust: peer.Trust, Version: peer.Version, Caps: peer.Caps,
	}
	name := peer.Name
	if name == "" {
		name = offer.SafetyWords
	}
	// The card is this offer; no event, so a surface shows one card.
	r := newPendingRequest(peer.Fingerprint, name, peer.Kind, IntentConnect, requestFromInviteJoin)
	r.run = func() error { return kd.inviteAnswer(st) }
	kd.mu.Lock()
	if kd.requests == nil {
		kd.requests = make(map[string]*pendingRequest)
	}
	kd.requests[peer.Fingerprint] = r
	kd.mu.Unlock()
	logger.Info("Invite read", "peer", identity.ShortCode(peer.Fingerprint), "asks", peer.Trust)
	return offer, nil
}

// AcceptInvite is AcceptRequest for an invite this device joined, with the
// person's answer to "this is my own device". Plain AcceptRequest, or own
// false, saves the inviter as a friend, whatever the invite asked for.
func (kd *KeibiDrop) AcceptInvite(fp string, ownDevice bool) error {
	fp = strings.TrimSpace(fp)
	if err := kd.AcceptBlocked(fp); err != nil {
		return err // the choice is not kept: the card asks again
	}
	trust := identity.TrustFriend
	if ownDevice {
		trust = identity.TrustMine
	}
	found := false
	kd.mu.Lock()
	for _, st := range kd.invites {
		if st.joined && st.peer.Fingerprint == fp {
			st.trust = trust
			found = true
		}
	}
	kd.mu.Unlock()
	if !found {
		return ErrNoSuchRequest
	}
	return kd.AcceptRequest(fp)
}

// inviteAnswer is the joiner's Connect: post the answer blob, save the
// inviter with the trust the person here chose, and connect.
func (kd *KeibiDrop) inviteAnswer(st *inviteState) error {
	logger := kd.logger.With("method", "invite-answer")
	kd.mu.Lock()
	trust := st.trust
	kd.mu.Unlock()
	defer kd.beginCall(st.peer.Fingerprint)()
	ctx := kd.callContext(st.peer.Fingerprint)
	own, err := kd.ownInviteBlob(trust, st.form)
	if err != nil {
		return err
	}
	blob, err := sealInviteBlob(st.key, own)
	if err != nil {
		return err
	}
	if _, err := kd.inviteCall(ctx, time.Minute, http.MethodPost, "invite/answer", st.id, map[string]any{"blob": blob}); err != nil {
		if ended := kd.callBusy(st.peer.Fingerprint); ended != nil {
			err = ended
		}
		logger.Warn("Answer not posted", "error", err)
		return err
	}
	kd.dropInvite(st.id)
	if err := kd.saveContact(st.peer.Fingerprint, "", st.peer.Name, st.peer.Kind, trust); err != nil {
		return err
	}
	logger.Info("Answered; connecting", "peer", identity.ShortCode(st.peer.Fingerprint))
	return waitForFriend(func() error { return kd.connectToContactNoKnock(st.peer.Fingerprint) })
}

// connectToContactNoKnock is ConnectToContact without the knock: the other
// side already knows this device is coming (it answered an invite, or it
// knocked first). Blocks like Connect. A busy word from fp ends it.
func (kd *KeibiDrop) connectToContactNoKnock(fp string) error {
	if err := kd.callBusy(fp); err != nil {
		return err
	}
	kd.stopListenLAN()
	if err := kd.AddPeerFingerprint(fp); err != nil {
		return err
	}
	err := kd.Connect()
	if busy := kd.callBusy(fp); err != nil && busy != nil {
		return busy
	}
	return err
}
