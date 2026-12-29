package knowledge

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"
)

// grant 是游标与查询视图的签名载荷，绑定主体、接收端、任务、用途、查询和目录修订。
type grant struct {
	Kind                   string `json:"k"`
	Subject                string `json:"s"`
	Recipient              string `json:"r"`
	Task                   string `json:"t"`
	Purpose                string `json:"p"`
	ContextVerified        bool   `json:"v,omitempty"`
	Fingerprint            string `json:"f"`
	CatalogDigest          string `json:"c"`
	IndexRevision          string `json:"i"`
	GovernanceRevision     int    `json:"g"`
	AuthorizationRevision  int    `json:"a"`
	DeliveryPolicyRevision int    `json:"d"`
	BindingRevision        int    `json:"b"`
	Offset                 int    `json:"o"`
	Expires                int64  `json:"e"`
}

// grantTTL 是签名凭据的有效期，过期后必须重新从第一页查询。
const grantTTL = 10 * time.Minute

func newSecret() ([]byte, error) {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return nil, err
	}
	return secret, nil
}

func (s *Service) seal(g grant) (string, error) {
	payload, err := json.Marshal(g)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, s.secret)
	mac.Write(payload)
	return base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

// open 校验签名、种类、有效期与全部绑定；任何不一致都按失效拒绝，不区分具体原因。
func (s *Service) open(token, kind string, st *State, id Identity, task, purpose, fingerprint string, checkFingerprint bool) (grant, error) {
	stale := NewProblem("CursorStale", "查询视图或分页位置已经失效，请从第一页重新查询。")
	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		return grant{}, stale
	}
	payload, err1 := base64.RawURLEncoding.DecodeString(parts[0])
	signature, err2 := base64.RawURLEncoding.DecodeString(parts[1])
	if err1 != nil || err2 != nil || base64.RawURLEncoding.EncodeToString(payload) != parts[0] ||
		base64.RawURLEncoding.EncodeToString(signature) != parts[1] {
		return grant{}, stale
	}
	mac := hmac.New(sha256.New, s.secret)
	mac.Write(payload)
	if !hmac.Equal(mac.Sum(nil), signature) {
		return grant{}, stale
	}
	var g grant
	if err := json.Unmarshal(payload, &g); err != nil || g.Kind != kind {
		return grant{}, stale
	}
	if s.now().Unix() > g.Expires {
		return grant{}, stale
	}
	if g.Subject != id.SubjectID || g.Recipient != id.RecipientProfile || g.Task != task || g.Purpose != purpose {
		return grant{}, stale
	}
	if checkFingerprint && g.Fingerprint != fingerprint {
		return grant{}, stale
	}
	binding := st.Catalog.TaskBindings[st.bindingIndex[task]]
	if g.CatalogDigest != st.Digest || g.IndexRevision != st.Catalog.IndexRevision ||
		g.GovernanceRevision != st.Catalog.GovernanceRevision ||
		g.AuthorizationRevision != st.Catalog.AuthorizationRevision ||
		g.DeliveryPolicyRevision != st.Catalog.DeliveryPolicyRevision ||
		g.BindingRevision != binding.BindingRevision {
		return grant{}, stale
	}
	return g, nil
}

func (s *Service) newGrant(kind string, st *State, id Identity, task, purpose, fingerprint string, offset int) grant {
	binding := st.Catalog.TaskBindings[st.bindingIndex[task]]
	return grant{
		Kind: kind, Subject: id.SubjectID, Recipient: id.RecipientProfile, Task: task, Purpose: purpose, Fingerprint: fingerprint,
		CatalogDigest: st.Digest, IndexRevision: st.Catalog.IndexRevision,
		GovernanceRevision: st.Catalog.GovernanceRevision, AuthorizationRevision: st.Catalog.AuthorizationRevision,
		DeliveryPolicyRevision: st.Catalog.DeliveryPolicyRevision, BindingRevision: binding.BindingRevision,
		Offset: offset, Expires: s.now().Add(grantTTL).Unix(),
	}
}
