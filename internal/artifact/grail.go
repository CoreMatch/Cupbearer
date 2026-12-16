// grail 来源：从 Grail 上游解析签名清单并取件（MC-Contract grail.yaml）。
//
// 验签链（端到端，失败必须显式，禁止降级）：
//
//	本地信任锚（凭据文件里的根公钥）
//	  → 验证密钥环（根密钥签名）
//	    → 按项目取公钥，验证版本清单签名
//	      → 取清单中的 digest，流式校验字节
//
// 消费方纪律（D10）：默认信任上游，但兜底限制不可省——哈希校验是硬要求，
// 字节流被大小上限约束；不代管任何外部凭据。
package artifact

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"HA-Cupbearer/internal/config"
	"HA-Cupbearer/internal/manifest"
)

// grail 线上结构（与 MC-Contract grail.yaml 对齐；只取 Cupbearer 需要的字段）。
type grailSignature struct {
	KeyID string `json:"key_id"`
	Alg   string `json:"alg"`
	Value string `json:"value"`
}

type grailEnvelope struct {
	Payload   json.RawMessage `json:"payload"`
	Signature grailSignature  `json:"signature"`
}

type grailKeyEntry struct {
	KeyID     string `json:"key_id"`
	Alg       string `json:"alg"`
	PublicKey string `json:"public_key"`
}

type grailKeyringPayload struct {
	Seq      int64                    `json:"seq"`
	Root     grailKeyEntry            `json:"root"`
	Projects map[string]grailKeyEntry `json:"projects"`
}

type grailResource struct {
	Name     string `json:"name"`
	Platform string `json:"platform"`
	Digest   string `json:"digest"`
	Size     int64  `json:"size"`
	URL      string `json:"url"`
}

type grailGraceInfo struct {
	RemoveAt string `json:"remove_at"`
}

type grailResolveResponse struct {
	Project   string          `json:"project"`
	Channel   string          `json:"channel"`
	Version   string          `json:"version"`
	Seq       int64           `json:"seq"`
	Yanked    bool            `json:"yanked"`
	Grace     *grailGraceInfo `json:"grace"`
	Resources []grailResource `json:"resources"`
	Signature grailSignature  `json:"signature"`
}

type grailVersionManifest struct {
	Project     string          `json:"project"`
	Channel     string          `json:"channel"`
	Version     string          `json:"version"`
	Seq         int64           `json:"seq"`
	Resources   []grailResource `json:"resources"`
	PublishedAt time.Time       `json:"published_at"`
}

// GrailArtifact is a verified selection that can be staged without resolving latest again.
type GrailArtifact struct {
	digestHex    string // 期望的 sha256 十六进制
	resourceName string // 清单里被选中的资源名
	fetchURL     string // 规范取件 URL（绝对）
	size         int64  // 清单声明大小（用于空间预检与流式上限）
	Version      string
	Channel      string
	publishedAt  time.Time
	graceNote    string // 非空 = 版本处于宽限期（警告，钉住部署允许继续）
}

// Digest 返回已解析资源的不可变内容摘要（sha256:<64hex>）。
// 交付计划据此核对"交付钉住的产物"与"上游解析出的产物"是同一份字节。
func (a *GrailArtifact) Digest() string { return "sha256:" + a.digestHex }

// Resource 返回已解析资源的名字。
func (a *GrailArtifact) Resource() string { return a.resourceName }

// Size 返回清单声明的资源字节数。
func (a *GrailArtifact) Size() int64 { return a.size }

// FetchTo 把已解析资源的字节流式取到 dst（同目录临时文件 → 长度与
// SHA-256 双校验 → 原子改名）。签名链在解析时已验过；这里保证落盘字节
// 与钉住的 digest/size 完全一致，任何不符都显式失败并清理临时文件。
func (a *GrailArtifact) FetchTo(ctx context.Context, creds *config.Credentials, dst string) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".grail-fetch-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	token := ""
	if creds != nil {
		token = creds.GrailReadToken
	}
	if err := downloadStream(ctx, a.fetchURL, token, tmp); err != nil {
		tmp.Close()
		return fmt.Errorf("fetch grail resource %s: %w", a.resourceName, err)
	}
	info, err := tmp.Stat()
	if err != nil {
		tmp.Close()
		return err
	}
	if a.size > 0 && info.Size() != a.size {
		tmp.Close()
		return fmt.Errorf("grail resource %s: fetched %d bytes, signed manifest declares %d", a.resourceName, info.Size(), a.size)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		tmp.Close()
		return err
	}
	sum, err := hashStream(tmp)
	if err != nil {
		tmp.Close()
		return err
	}
	if sum != a.digestHex {
		tmp.Close()
		return fmt.Errorf("grail resource %s: sha256 %s does not match pinned digest %s", a.resourceName, sum, a.digestHex)
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dst)
}

// grailClient 是面向单个 Grail 节点的最小客户端。
type grailClient struct {
	baseURL string
	token   string // 读凭据，可为空（公开节点的 release 匿名读）
	http    *http.Client
}

func newGrailClient(baseURL, token string) *grailClient {
	return &grailClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		http:    &http.Client{Timeout: 10 * time.Minute},
	}
}

type grailHTTPError struct {
	path   string
	status int
	body   string
}

func (e *grailHTTPError) Error() string {
	return fmt.Sprintf("GET %s -> %d: %s", e.path, e.status, e.body)
}

func (g *grailClient) getJSON(ctx context.Context, path string, query url.Values, out any) error {
	u := g.baseURL + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	if g.token != "" {
		req.Header.Set("Authorization", "Bearer "+g.token)
	}
	resp, err := g.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return &grailHTTPError{path, resp.StatusCode, strings.TrimSpace(string(snippet))}
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// verifyEnvelope 用公钥验证信封签名（只对信封内的 payload 字节验签），
// 并把负载反序列化到 out。
func verifyGrailEnvelope(env *grailEnvelope, pub ed25519.PublicKey, out any) error {
	if env.Signature.Alg != "ed25519" {
		return fmt.Errorf("unsupported grail signature alg %q", env.Signature.Alg)
	}
	sig, err := base64.StdEncoding.DecodeString(env.Signature.Value)
	if err != nil {
		return fmt.Errorf("decode grail signature: %w", err)
	}
	if !ed25519.Verify(pub, env.Payload, sig) {
		return fmt.Errorf("grail signature verification failed (key %s)", env.Signature.KeyID)
	}
	if out != nil {
		if err := json.Unmarshal(env.Payload, out); err != nil {
			return fmt.Errorf("parse grail payload: %w", err)
		}
	}
	return nil
}

func decodeGrailPublicKey(b64 string) (ed25519.PublicKey, error) {
	b, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("decode grail public key: %w", err)
	}
	if len(b) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("grail public key size %d, want %d", len(b), ed25519.PublicKeySize)
	}
	return ed25519.PublicKey(b), nil
}

// ResolveGrailVersion 返回 grail 来源实际解析到的版本字符串
// （latest 为动态结果，钉住时为钉住值本身）。供编排器把版本目录
// 与软链对齐到真实取件版本。
func ResolveGrailVersion(ctx context.Context, m *manifest.Manifest, creds *config.Credentials) (string, error) {
	art, err := ResolveGrailArtifact(ctx, m, creds)
	if err != nil {
		return "", err
	}
	return art.Version, nil
}

// VerifyGrailSource 是 grail 来源的前置检查：解析 + 端到端验签（只做
// 元数据层，不下载字节）。返回可读的核对摘要；任何环节失败显式返回错误。
func VerifyGrailSource(ctx context.Context, m *manifest.Manifest, creds *config.Credentials) (string, error) {
	art, err := ResolveGrailArtifact(ctx, m, creds)
	if err != nil {
		return "", err
	}
	short := art.digestHex
	if len(short) > 12 {
		short = short[:12]
	}
	detail := fmt.Sprintf("grail %s/%s resolved version=%s (digest sha256:%s…, signature chain verified)",
		m.Baremetal.Artifact.Grail.Project, art.Channel, art.Version, short)
	if art.graceNote != "" {
		detail += " WARNING: version in grace period; pinned deploy proceeds"
	}
	return detail, nil
}

// ResolveGrailArtifact verifies the latest eligible artifact or an explicitly pinned artifact.
func ResolveGrailArtifact(ctx context.Context, m *manifest.Manifest, creds *config.Credentials) (*GrailArtifact, error) {
	if creds == nil || creds.GrailRootPublicKey == "" {
		return nil, fmt.Errorf("grail source requires grail_root_public_key in the credentials file (trust anchor)")
	}
	anchor, err := decodeGrailPublicKey(creds.GrailRootPublicKey)
	if err != nil {
		return nil, fmt.Errorf("grail trust anchor: %w", err)
	}

	g := m.Baremetal.Artifact.Grail
	cl := newGrailClient(g.BaseURL, creds.GrailReadToken)

	// 1. 密钥环：锚点验签。
	var krEnv grailEnvelope
	if err := cl.getJSON(ctx, "/v1/keyring", nil, &krEnv); err != nil {
		return nil, fmt.Errorf("fetch grail keyring: %w", err)
	}
	var kr grailKeyringPayload
	if err := verifyGrailEnvelope(&krEnv, anchor, &kr); err != nil {
		return nil, fmt.Errorf("grail keyring: %w", err)
	}
	entry, ok := kr.Projects[g.Project]
	if !ok {
		return nil, fmt.Errorf("grail keyring has no project %q (keyring seq=%d)", g.Project, kr.Seq)
	}
	projectPub, err := decodeGrailPublicKey(entry.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("grail project key: %w", err)
	}

	version := m.EffectiveGrailVersion()
	channels := []string{g.Channel}
	if version == "latest" {
		switch g.Channel {
		case "ci":
			channels = append(channels, "candidate", "release")
		case "candidate":
			channels = append(channels, "release")
		}
	}

	var best *GrailArtifact
	var unavailable error
	for i, channel := range channels {
		art, err := cl.resolveChannel(ctx, projectPub, g.Project, channel, version, m.EffectiveGrailPlatform())
		if err != nil {
			var status *grailHTTPError
			if errors.As(err, &status) && status.path == grailResolvePath(g.Project, channel) &&
				((len(channels) > 1 && status.status == http.StatusNotFound) ||
					(i > 0 && (status.status == http.StatusUnauthorized || status.status == http.StatusForbidden))) {
				if unavailable == nil {
					unavailable = err
				}
				continue
			}
			return nil, err
		}
		// Grail versions are opaque and sequences are scoped to each channel.
		if best == nil || (!best.publishedAt.IsZero() && art.publishedAt.After(best.publishedAt)) {
			best = art
		}
	}
	if best == nil {
		return nil, unavailable
	}
	return best, nil
}

func grailResolvePath(project, channel string) string {
	return fmt.Sprintf("/v1/projects/%s/channels/%s/resolve", project, channel)
}

func (cl *grailClient) resolveChannel(ctx context.Context, projectPub ed25519.PublicKey, project, channel, version, platform string) (*GrailArtifact, error) {
	q := url.Values{"version": {version}, "platform": {platform}}
	var rr grailResolveResponse
	if err := cl.getJSON(ctx, grailResolvePath(project, channel), q, &rr); err != nil {
		return nil, fmt.Errorf("grail resolve (%s/%s version=%s): %w", project, channel, version, err)
	}
	if version == "latest" && rr.Grace != nil {
		return nil, fmt.Errorf("grail latest %s/%s/%s is in grace period", project, channel, rr.Version)
	}
	if rr.Yanked {
		return nil, fmt.Errorf("grail version %s/%s/%s is yanked; refusing to deploy", project, channel, rr.Version)
	}

	// 3. 版本清单：项目密钥验签（签名覆盖 digest，字节的完整性由此传导）。
	var env grailEnvelope
	if err := cl.getJSON(ctx, fmt.Sprintf("/v1/projects/%s/channels/%s/versions/%s", project, channel, rr.Version), nil, &env); err != nil {
		return nil, fmt.Errorf("fetch grail version manifest: %w", err)
	}
	var vm grailVersionManifest
	if err := verifyGrailEnvelope(&env, projectPub, &vm); err != nil {
		return nil, fmt.Errorf("grail version manifest: %w", err)
	}
	if vm.Project != project || vm.Channel != channel || vm.Version != rr.Version || vm.Seq != rr.Seq ||
		(version != "latest" && vm.Version != version) {
		return nil, fmt.Errorf("grail resolve result disagrees with signed manifest (possible tampering mid-chain)")
	}

	// 4. 选平台资源（精确匹配或 any）。
	var res *grailResource
	for i := range vm.Resources {
		if vm.Resources[i].Platform == platform || vm.Resources[i].Platform == "any" {
			res = &vm.Resources[i]
			break
		}
	}
	if res == nil {
		return nil, fmt.Errorf("grail manifest %s/%s/%s has no resource for platform %s", project, channel, rr.Version, platform)
	}
	if !strings.HasPrefix(res.Digest, "sha256:") || len(res.Digest) != len("sha256:")+64 {
		return nil, fmt.Errorf("grail resource digest malformed: %q", res.Digest)
	}

	out := &GrailArtifact{
		digestHex:    strings.TrimPrefix(res.Digest, "sha256:"),
		resourceName: res.Name,
		fetchURL:     cl.baseURL + res.URL,
		size:         res.Size,
		Version:      vm.Version,
		Channel:      vm.Channel,
		publishedAt:  vm.PublishedAt,
	}
	if rr.Grace != nil {
		out.graceNote = fmt.Sprintf("grail version %s/%s/%s is in grace period (removal at %s); pinned deploy proceeds",
			project, channel, rr.Version, rr.Grace.RemoveAt)
	}
	return out, nil
}
