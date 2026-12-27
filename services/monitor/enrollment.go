package monitor

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ITG-Labs/sylph/pkg/telemetry"
	"github.com/google/uuid"
)

var (
	errGone        = errors.New("enrollment unavailable")
	errMismatch    = errors.New("fingerprint mismatch")
	errInvalidCSR  = errors.New("invalid certificate request")
	errInvalidData = errors.New("invalid input")
	errWaiting     = errors.New("awaiting approval")
)

type hostInput struct {
	Name        string `json:"name"`
	Location    string `json:"location"`
	LogsAllowed bool   `json:"logs_allowed"`
}

type enrollmentRequest struct {
	ID          string    `json:"id"`
	HostID      string    `json:"host_id"`
	Status      string    `json:"status"`
	Fingerprint string    `json:"fingerprint,omitempty"`
	ExpiresAt   time.Time `json:"expires_at"`
}

type enrollmentToken struct {
	enrollmentRequest
	Token           string `json:"token"`
	ServerName      string `json:"server_name"`
	RootFingerprint string `json:"root_fingerprint"`
}

func newSecret() string {
	var b [32]byte
	rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func secretHash(value string) []byte {
	sum := sha256.Sum256([]byte(value))
	return sum[:]
}

func validSecret(s string) bool {
	if len(s) != base64.RawURLEncoding.EncodedLen(32) {
		return false
	}
	_, err := base64.RawURLEncoding.Strict().DecodeString(s)
	return err == nil
}

func validText(s string, maxRunes int) bool {
	if s == "" || !utf8.ValidString(s) || strings.TrimSpace(s) != s || utf8.RuneCountInString(s) > maxRunes {
		return false
	}
	for _, c := range s {
		if unicode.IsControl(c) || c == '\u2028' || c == '\u2029' {
			return false
		}
	}
	return true
}

const insertAudit = `INSERT INTO audit(at,actor,action,target,outcome) VALUES(?,?,?,?,?)`

func (reg *Registry) auditDenial(ctx context.Context, actor, action string) error {
	if err := reg.check(ctx); err != nil {
		return err
	}
	return reg.writeTrust(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, insertAudit, reg.now().Unix(), actor, action, "", "denied")
		return err
	})
}

func (reg *Registry) transition(ctx context.Context, actor, action string, target *string, change func(*sql.Tx, time.Time) error) error {
	if err := reg.Ready(ctx); err != nil {
		return err
	}
	if !validText(actor, 64) || *target != "" && uuid.Validate(*target) != nil {
		if err := reg.auditDenial(ctx, "unknown", action); err != nil {
			return err
		}
		return errInvalidData
	}
	var result error
	err := reg.writeTrust(ctx, func(tx *sql.Tx) error {
		now := reg.now().UTC().Truncate(time.Second)
		result = change(tx, now)
		outcome := "ok"
		switch result {
		case nil:
		case errGone, errMismatch, errInactive, errInvalidData, errInvalidCSR, telemetry.ErrRenewTooEarly:
			outcome = "denied"
		default:
			return result
		}
		_, err := tx.ExecContext(ctx, insertAudit, now.Unix(), actor, action, *target, outcome)
		return err
	})
	if err != nil {
		return err
	}
	return result
}

func invalidateHost(ctx context.Context, tx *sql.Tx, host, status string, now time.Time) error {
	res, err := tx.ExecContext(ctx, "UPDATE hosts SET status=? WHERE id=?", status, host)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return errGone
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM collector_contact WHERE host_id=?1;
		DELETE FROM collector_parts WHERE host_id=?1`, host); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE credentials SET revoked_at=? WHERE host_id=? AND revoked_at IS NULL`, now.Unix(), host); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE requests SET status='revoked', token_hash=NULL, secret_hash=NULL
		WHERE host_id=? AND (token_hash IS NOT NULL OR secret_hash IS NOT NULL)`, host)
	return err
}

func (api *API) Revoke(ctx context.Context, hostID, actor string) error {
	api.mu.Lock()
	defer api.mu.Unlock()
	err := api.reg.transition(ctx, actor, "revoke", &hostID, func(tx *sql.Tx, now time.Time) error {
		return invalidateHost(ctx, tx, hostID, "revoked", now)
	})
	if err == nil {
		api.disconnect(hostID)
	}
	return err
}

func (api *API) invite(ctx context.Context, actor, host string, input *hostInput) (enrollmentToken, error) {
	action := "enroll"
	if input != nil {
		host = uuid.NewString()
		action = "create"
	} else {
		api.mu.Lock()
		defer api.mu.Unlock()
	}
	pin, err := telemetry.Fingerprint(api.sylphCA.PublicKey)
	if err != nil {
		return enrollmentToken{}, err
	}
	result := enrollmentToken{
		enrollmentRequest: enrollmentRequest{ID: uuid.NewString(), HostID: host, Status: "pending"},
		Token:             newSecret(), ServerName: "monitor.sylph.internal", RootFingerprint: pin,
	}
	err = api.reg.transition(ctx, actor, action, &host, func(tx *sql.Tx, now time.Time) error {
		if input != nil {
			if !validText(input.Name, 128) || input.Location != "" && !validText(input.Location, 128) {
				return errInvalidData
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO hosts(id,name,location,logs_allowed) VALUES(?,?,?,?)`,
				host, input.Name, input.Location, input.LogsAllowed); err != nil {
				return err
			}
		} else if err := invalidateHost(ctx, tx, host, "pending", now); err != nil {
			return err
		}
		result.ExpiresAt = now.Add(10 * time.Minute)
		_, err := tx.ExecContext(ctx, `INSERT INTO requests(id,host_id,token_hash,actor,status,expires_at) VALUES(?,?,?,?,?,?)`,
			result.ID, host, secretHash(result.Token), actor, result.Status, result.ExpiresAt.Unix())
		return err
	})
	if err != nil {
		return enrollmentToken{}, err
	}
	if input == nil {
		api.disconnect(host)
	}
	return result, nil
}

func parseCSR(der []byte) (*x509.CertificateRequest, string, error) {
	if len(der) > 8192 {
		return nil, "", errInvalidCSR
	}
	csr, err := x509.ParseCertificateRequest(der)
	if err != nil || csr.SignatureAlgorithm == x509.SHA1WithRSA || csr.SignatureAlgorithm == x509.ECDSAWithSHA1 {
		return nil, "", errInvalidCSR
	}
	switch key := csr.PublicKey.(type) {
	case *ecdsa.PublicKey, ed25519.PublicKey:
	case *rsa.PublicKey:
		if key.N.BitLen() < 2048 || key.N.BitLen() > 4096 {
			return nil, "", errInvalidCSR
		}
	default:
		return nil, "", errInvalidCSR
	}
	if csr.CheckSignature() != nil {
		return nil, "", errInvalidCSR
	}
	fp, err := telemetry.Fingerprint(csr.PublicKey)
	return csr, fp, err
}

func expireRequests(ctx context.Context, tx *sql.Tx, now time.Time) error {
	if _, err := tx.ExecContext(ctx, `UPDATE credentials SET revoked_at=?
		WHERE request_id IN (SELECT id FROM requests WHERE secret_hash IS NOT NULL AND status='approved' AND expires_at<=?)
		AND revoked_at IS NULL`, now.Unix(), now.Unix()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE hosts SET status='pending' WHERE status='active' AND id IN (
		SELECT host_id FROM requests WHERE secret_hash IS NOT NULL AND status='approved' AND expires_at<=?)`, now.Unix()); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE requests SET status='expired',token_hash=NULL,secret_hash=NULL
		WHERE (token_hash IS NOT NULL OR secret_hash IS NOT NULL) AND expires_at<=?`, now.Unix())
	return err
}

func (reg *Registry) Claim(ctx context.Context, token string, csr []byte, now time.Time) (telemetry.Pending, error) {
	_, fp, parseErr := parseCSR(csr)
	var pending telemetry.Pending
	err := reg.transition(ctx, collector, "claim", &pending.ID, func(tx *sql.Tx, current time.Time) error {
		if parseErr != nil {
			return parseErr
		}
		if now.IsZero() {
			now = current
		}
		if err := expireRequests(ctx, tx, now); err != nil {
			return err
		}
		pending.Secret, pending.Fingerprint = newSecret(), fp
		var expiry int64
		err := tx.QueryRowContext(ctx, `UPDATE requests SET status='claimed',token_hash=NULL,secret_hash=?,csr=?,fingerprint=?
			WHERE token_hash=? AND status='pending' AND expires_at>?
			AND NOT EXISTS (SELECT 1 FROM requests old JOIN credentials c ON c.request_id=old.id
				WHERE old.host_id=requests.host_id AND old.fingerprint=?)
			RETURNING id,expires_at`, secretHash(pending.Secret), csr, fp, secretHash(token), now.Unix(), fp).Scan(&pending.ID, &expiry)
		if errors.Is(err, sql.ErrNoRows) {
			return errGone
		}
		pending.ExpiresAt = time.Unix(expiry, 0).UTC()
		return err
	})
	if err != nil {
		return telemetry.Pending{}, err
	}
	return pending, nil
}

func (api *API) request(ctx context.Context, actor, id string) (enrollmentRequest, error) {
	var req enrollmentRequest
	err := api.reg.transition(ctx, actor, "request", &id, func(tx *sql.Tx, now time.Time) error {
		if err := expireRequests(ctx, tx, now); err != nil {
			return err
		}
		var expiry int64
		err := tx.QueryRowContext(ctx, `SELECT id,host_id,status,coalesce(fingerprint,''),expires_at FROM requests WHERE id=?`,
			id).Scan(&req.ID, &req.HostID, &req.Status, &req.Fingerprint, &expiry)
		if errors.Is(err, sql.ErrNoRows) {
			return errGone
		}
		req.ExpiresAt = time.Unix(expiry, 0).UTC()
		return err
	})
	return req, err
}

func (api *API) Approve(ctx context.Context, actor, id, fingerprint string) error {
	return api.decide(ctx, actor, id, "approve", fingerprint)
}

func (api *API) decide(ctx context.Context, actor, id, action, fingerprint string) error {
	return api.reg.transition(ctx, actor, action, &id, func(tx *sql.Tx, now time.Time) error {
		if err := expireRequests(ctx, tx, now); err != nil {
			return err
		}
		var host, status, bound string
		var der []byte
		err := tx.QueryRowContext(ctx, `SELECT host_id,status,coalesce(fingerprint,''),csr FROM requests
			WHERE id=? AND status IN ('pending','claimed') AND expires_at>?`, id, now.Unix()).Scan(&host, &status, &bound, &der)
		if errors.Is(err, sql.ErrNoRows) {
			return errGone
		}
		if err != nil {
			return err
		}
		if action == "reject" || status != "claimed" || fingerprint != bound {
			if _, err := tx.ExecContext(ctx, `UPDATE requests SET status='rejected',token_hash=NULL,secret_hash=NULL WHERE id=?`, id); err != nil {
				return err
			}
			if action == "reject" {
				return nil
			}
			return errMismatch
		}
		csr, actual, err := parseCSR(der)
		if err != nil || actual != bound {
			return errors.New("invalid stored request")
		}
		identity := Identity{HostID: host}
		err = tx.QueryRowContext(ctx, `UPDATE hosts SET status='active',generation=generation+1
			WHERE id=? AND status='pending' RETURNING generation`, host).Scan(&identity.Generation)
		if err != nil {
			return err
		}
		if _, err := api.issue(ctx, tx, identity, id, csr.PublicKey, now); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE requests SET status='approved' WHERE id=?", id)
		return err
	})
}

func (api *API) poll(ctx context.Context, id, secret string) (telemetry.Credential, error) {
	var credential telemetry.Credential
	err := api.reg.transition(ctx, collector, "poll", &id, func(tx *sql.Tx, now time.Time) error {
		if err := expireRequests(ctx, tx, now); err != nil {
			return err
		}
		var status string
		err := tx.QueryRowContext(ctx, `SELECT status FROM requests WHERE id=? AND secret_hash=? AND expires_at>?`,
			id, secretHash(secret), now.Unix()).Scan(&status)
		if errors.Is(err, sql.ErrNoRows) {
			return errGone
		}
		if err != nil {
			return err
		}
		if status == "claimed" {
			return errWaiting
		}
		if status != "approved" {
			return errGone
		}
		var der []byte
		var generation uint64
		err = tx.QueryRowContext(ctx, `SELECT c.cert_der,c.generation FROM credentials c JOIN hosts h ON c.host_id=h.id
			WHERE c.request_id=? AND c.revoked_at IS NULL AND c.expires_at>? AND h.status='active' AND h.generation=c.generation`,
			id, now.Unix()).Scan(&der, &generation)
		if errors.Is(err, sql.ErrNoRows) {
			return errGone
		}
		if err != nil {
			return err
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return err
		}
		credential = api.credential(cert, generation)
		_, err = tx.ExecContext(ctx, "UPDATE requests SET status='issued',secret_hash=NULL WHERE id=?", id)
		return err
	})
	if err != nil {
		return telemetry.Credential{}, err
	}
	return credential, nil
}

type enrollmentLimits struct {
	mu     sync.Mutex
	minute int64
	counts map[string]int
}

func (l *enrollmentLimits) allow(now func() time.Time, key string, max int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if minute := now().Unix() / 60; l.counts == nil || minute > l.minute {
		l.minute = minute
		l.counts = make(map[string]int)
	}
	n := l.counts[key]
	if n >= max || n == 0 && len(l.counts) >= 4096 {
		return false
	}
	l.counts[key] = n + 1
	return true
}

func writeAPIError(w http.ResponseWriter, status int, field string) {
	message := http.StatusText(status)
	writeEnrollmentJSON(w, status, map[string]string{
		"code": strings.ToLower(strings.ReplaceAll(message, " ", "_")), "message": message, "field": field,
	})
}

func writeEnrollmentJSON(w http.ResponseWriter, status int, data any) {
	if data != nil {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(status)
	if data != nil {
		_ = json.NewEncoder(w).Encode(data)
	}
}

func (api *API) serveEnrollment(w http.ResponseWriter, r *http.Request, action string) {
	ctx, id := r.Context(), r.PathValue("id")
	actor := collector
	deny := func(code int) {
		if err := api.reg.auditDenial(ctx, actor, action); err != nil {
			code = http.StatusServiceUnavailable
		}
		writeAPIError(w, code, "")
	}
	now := api.reg.now
	if action == "claim" || action == "poll" {
		ip, _, _ := net.SplitHostPort(r.RemoteAddr)
		max := 60
		if action == "poll" {
			max = 180
		}
		if !api.limits.allow(now, action+":ip:"+ip, max) {
			deny(429)
			return
		}
	} else if action != "renew" {
		actor = r.Header.Get("X-Sylph-Actor")
		if !validText(actor, 64) || len(r.Header.Values("X-Sylph-Actor")) != 1 {
			actor = "unknown"
			deny(400)
			return
		}
	}
	if r.URL.RawQuery != "" {
		deny(400)
		return
	}
	var input hostInput
	var claim struct {
		Token string `json:"token"`
		CSR   []byte `json:"csr"`
	}
	var poll struct {
		ID     string `json:"id"`
		Secret string `json:"secret"`
	}
	var approve struct {
		Fingerprint string `json:"fingerprint"`
	}
	var body any
	switch action {
	case "create":
		body = &input
	case "claim":
		body = &claim
	case "poll":
		body = &poll
	case "approve":
		body = &approve
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
	if err != nil {
		deny(413)
		return
	}
	if body != nil || len(data) > 0 {
		if body == nil {
			body = &struct{}{}
		}
		src := strings.TrimSpace(string(data))
		d := json.NewDecoder(strings.NewReader(src))
		d.DisallowUnknownFields()
		if !strings.HasPrefix(src, "{") || !utf8.Valid(data) || d.Decode(body) != nil || d.Decode(new(any)) != io.EOF {
			deny(400)
			return
		}
	}
	var result any
	status := http.StatusNoContent
	switch action {
	case "create":
		result, err = api.invite(ctx, actor, "", &input)
		status = http.StatusCreated
	case "enroll":
		result, err = api.invite(ctx, actor, id, nil)
		status = http.StatusCreated
	case "request":
		result, err = api.request(ctx, actor, id)
		status = http.StatusOK
	case "approve":
		err = api.Approve(ctx, actor, id, approve.Fingerprint)
	case "reject":
		err = api.decide(ctx, actor, id, action, "")
	case "revoke":
		err = api.Revoke(ctx, id, actor)
	case "claim":
		if !validSecret(claim.Token) {
			deny(400)
			return
		}
		if !api.limits.allow(now, "token:"+string(secretHash(claim.Token)), 10) {
			deny(429)
			return
		}
		result, err = api.reg.Claim(ctx, claim.Token, claim.CSR, time.Time{})
		status = http.StatusOK
	case "poll":
		if uuid.Validate(poll.ID) != nil || !validSecret(poll.Secret) {
			deny(400)
			return
		}
		if !api.limits.allow(now, "request:"+poll.ID, 90) {
			deny(429)
			return
		}
		result, err = api.poll(ctx, poll.ID, poll.Secret)
		status = http.StatusOK
	case "renew":
		result, err = api.renew(ctx, r.TLS.PeerCertificates[0])
		status = http.StatusOK
	}
	switch err {
	case nil:
		writeEnrollmentJSON(w, status, result)
	case errWaiting:
		writeEnrollmentJSON(w, 202, map[string]string{"status": "claimed"})
	case errGone:
		writeAPIError(w, 410, "")
	case errMismatch:
		writeAPIError(w, 409, "fingerprint")
	case errInvalidCSR:
		writeAPIError(w, 400, "csr")
	case errInvalidData:
		writeAPIError(w, 400, "")
	case errInactive:
		writeAPIError(w, 403, "")
	case telemetry.ErrRenewTooEarly:
		writeEnrollmentJSON(w, http.StatusConflict, map[string]string{
			"code": "renewal_too_early", "message": telemetry.ErrRenewTooEarly.Error(), "field": "",
		})
	default:
		writeAPIError(w, 503, "")
	}
}
