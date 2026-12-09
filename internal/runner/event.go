package runner

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"
)

const (
	webhookBodyLimit = 16 << 10
	pinEvent         = "branch.tip_changed"
	signatureWindow  = 5 * time.Minute
)

func stableID(value string) []byte {
	id := sha256.Sum256([]byte(value))
	return id[:16]
}

type event struct {
	ID         string `json:"delivery_id"`
	Event      string `json:"event"`
	Repository string `json:"repository_id"`
	Lore       string `json:"native_repository_id"`
	Branch     struct {
		ID       string `json:"id"`
		Revision string `json:"revision"`
		Previous string `json:"previous_revision"`
	} `json:"branch"`
}

func signature(secret, timestamp, id string, body []byte) []byte {
	m := hmac.New(sha256.New, []byte(secret))
	_, _ = io.WriteString(m, timestamp+"."+id+".")
	_, _ = m.Write(body)
	return m.Sum(nil)
}

var errWebhookAuth = errors.New("invalid delivery authentication")
var errWebhookShape = errors.New("invalid delivery")
var errWebhookScope = errors.New("delivery outside runner scope")

func authenticate(r *http.Request, now time.Time, c Config, secret string) (event, error) {
	id, stamp, signed, kind := r.Header.Get("X-SourceLab-Delivery"), r.Header.Get("X-SourceLab-Timestamp"),
		r.Header.Get("X-SourceLab-Signature"), r.Header.Get("X-SourceLab-Event")
	var e event
	for _, h := range []string{"X-SourceLab-Delivery", "X-SourceLab-Timestamp", "X-SourceLab-Signature", "X-SourceLab-Event"} {
		if len(r.Header.Values(h)) != 1 {
			return e, errWebhookAuth
		}
	}
	sec, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil || strconv.FormatInt(sec, 10) != stamp || !uuidID(id) || sec < now.Add(-signatureWindow).Unix() || sec > now.Add(signatureWindow).Unix() ||
		len(signed) != len("sha256=")+64 || signed[:len("sha256=")] != "sha256=" {
		return e, errWebhookAuth
	}
	got, err := hex.DecodeString(signed[len("sha256="):])
	if err != nil {
		return e, errWebhookAuth
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, webhookBodyLimit+1))
	if err != nil || len(body) > webhookBodyLimit {
		return e, errWebhookShape
	}
	if !hmac.Equal(got, signature(secret, stamp, id, body)) {
		return e, errWebhookAuth
	}
	if json.Unmarshal(body, &e) != nil || e.ID != id || e.Event != kind {
		return event{}, errWebhookShape
	}
	if e.Repository != c.RepositoryID {
		return event{}, errWebhookScope
	}
	if kind == "ping" {
		return e, nil
	}
	if kind != pinEvent || e.Lore != c.LoreRepositoryID {
		return event{}, errWebhookScope
	}
	if !hexID(e.Branch.ID, 32) || !hexID(e.Branch.Revision, 64) || !hexID(e.Branch.Previous, 64) || e.Branch.Previous == e.Branch.Revision {
		return event{}, errWebhookShape
	}
	return e, nil
}
