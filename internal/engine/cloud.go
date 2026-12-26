package engine

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
)

// Only non-secret references live in the registry. CheckRemote also runs inside
// SQLite transactions, so it must never perform a DB lookup or take a vault lock.
type CloudRegistry struct {
	vault *vault.Vault
	refs  sync.Map // authorized root -> cloudRef
}

type cloudRef struct{ id, owner string }

type CloudConfig struct {
	Name     string `json:"name"`
	Folder   string `json:"folder"`
	Provider string `json:"provider"`
	Region   string `json:"region"`             // AWS region or R2 account ID
	Endpoint string `json:"endpoint,omitempty"` // WebDAV HTTPS base, not the authorized folder
	User     string `json:"user"`
	Secret   string `json:"secret"`
}

var (
	cloudName        = regexp.MustCompile(`^[a-z][a-z0-9]{1,23}$`)
	bucketName       = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	awsRegion        = regexp.MustCompile(`^[a-z]{2}(-[a-z]+){1,3}-[1-9]$`)
	r2Account        = regexp.MustCompile(`^[a-f0-9]{32}$`)
	ErrCloudConflict = errors.New("网盘名称已使用，请换一个名称")
	ErrCloudInvalid  = errors.New("请检查网盘类型、连接名、接入点、授权目录和账号信息")
	ErrCloudProbe    = errors.New("无法列出网盘目录。请核对凭据、目录是否存在及列目录权限，或检查服务器网络")
)

func (c CloudConfig) Root() string { return c.Name + ":" + c.Folder }

// Do not accept arbitrary backend names, command options or config files.
func (c CloudConfig) valid() bool {
	if !cloudName.MatchString(c.Name) || len(c.Folder) > 512 || ValidateRcloneRoots([]string{c.Root()}) != nil {
		return false
	}
	for _, value := range []string{c.User, c.Secret} {
		if strings.TrimSpace(value) == "" || len(value) > 1024 || strings.ContainsAny(value, "\x00\r\n") {
			return false
		}
	}
	if c.Provider == "webdav" {
		return c.Region == "" && parseDAVEndpoint(c.Endpoint) != nil
	}
	if c.Endpoint != "" {
		return false
	}
	if c.Provider == "jianguoyun" {
		return c.Region == ""
	}
	bucket, _, _ := strings.Cut(c.Folder, "/")
	if !bucketName.MatchString(bucket) || strings.Contains(bucket, "..") {
		return false
	}
	return (c.Provider == "aws" && awsRegion.MatchString(c.Region)) || (c.Provider == "r2" && r2Account.MatchString(c.Region))
}

// Only called with validated configurations. Old vault records have an
// implicit endpoint; their owners can rotate via the generic WebDAV form.
func (c CloudConfig) davEndpoint() *url.URL {
	switch c.Provider {
	case "jianguoyun":
		return parseDAVEndpoint("https://dav.jianguoyun.com/dav/")
	case "webdav":
		return parseDAVEndpoint(c.Endpoint)
	}
	return nil
}

func (c CloudConfig) canRotateTo(next CloudConfig) bool {
	if c.Root() != next.Root() || c.Region != next.Region {
		return false
	}
	if endpoint := c.davEndpoint(); endpoint != nil {
		other := next.davEndpoint()
		return other != nil && (next.Provider == c.Provider || next.Provider == "webdav") &&
			endpoint.String() == other.String() && c.User == next.User
	}
	return c.Provider == next.Provider
}

func isolatedRcloneEnv(env []string) []string {
	// A managed remote must never inherit options (e.g. endpoint overrides)
	// from the service's legacy remotes. Do not change the parent environment.
	env = slices.DeleteFunc(env, func(kv string) bool { return strings.HasPrefix(strings.ToUpper(kv), "RCLONE_") })
	return append(env, "RCLONE_CONFIG="+os.DevNull)
}

func (c CloudConfig) environment(ctx context.Context, env []string) ([]string, error) {
	env = isolatedRcloneEnv(env)
	prefix := "RCLONE_CONFIG_" + strings.ToUpper(c.Name) + "_"
	if endpoint := c.davEndpoint(); endpoint != nil {
		// The subprocess only needs loopback. Never send its capability or
		// Basic credentials through a proxy inherited from the service.
		env = slices.DeleteFunc(env, func(kv string) bool {
			key, _, _ := strings.Cut(kv, "=")
			return strings.HasSuffix(strings.ToUpper(key), "_PROXY")
		})
		local, token, err := startDAVBridge(ctx, endpoint, c.Folder)
		if err != nil {
			return nil, err
		}
		return append(env, prefix+"TYPE=webdav", prefix+"URL="+local, prefix+"HEADERS="+davCapability+","+token,
			prefix+"VENDOR=other", prefix+"USER="+c.User, prefix+"PASS="+c.Secret), nil
	}
	env = append(env, prefix+"TYPE=s3", prefix+"ACCESS_KEY_ID="+c.User, prefix+"SECRET_ACCESS_KEY="+c.Secret, prefix+"NO_CHECK_BUCKET=true")
	if c.Provider == "r2" {
		return append(env, prefix+"PROVIDER=Cloudflare", prefix+"REGION=auto", prefix+"ENDPOINT=https://"+c.Region+".r2.cloudflarestorage.com"), nil
	}
	return append(env, prefix+"PROVIDER=AWS", prefix+"REGION="+c.Region), nil
}

func (r *ResticEngine) LoadCloud(ctx context.Context, db *store.DB, v *vault.Vault) error {
	registry := &CloudRegistry{vault: v}
	rows, err := db.SQL.QueryContext(ctx, `SELECT name,id,owner_id FROM credentials WHERE kind=? AND revoked_at IS NULL`, vault.CloudKind)
	if err != nil {
		return err
	}
	defer rows.Close()
	roots := slices.Clone(r.RcloneRoots)
	for rows.Next() {
		var root string
		var ref cloudRef
		if err := rows.Scan(&root, &ref.id, &ref.owner); err != nil {
			return err
		}
		name, _, _ := strings.Cut(root, ":")
		for _, other := range roots {
			otherName, _, _ := strings.Cut(other, ":")
			if strings.EqualFold(name, otherName) {
				return ErrCloudConflict
			}
		}
		roots = append(roots, root)
		registry.refs.Store(root, ref)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := ValidateRcloneRoots(roots); err != nil {
		return err
	}
	r.Cloud = registry
	return nil
}

func (r *ResticEngine) ManagedRoots(owner string) []string {
	roots := []string{}
	if r.Cloud != nil {
		r.Cloud.refs.Range(func(key, value any) bool {
			if value.(cloudRef).owner == owner {
				roots = append(roots, key.(string))
			}
			return true
		})
	}
	slices.Sort(roots)
	return roots
}

func (r *ResticEngine) cloudRef(root string) (cloudRef, bool) {
	if r.Cloud != nil {
		if v, ok := r.Cloud.refs.Load(root); ok {
			return v.(cloudRef), true
		}
	}
	return cloudRef{}, false
}

func (r *ResticEngine) readCloud(ctx context.Context, root string, ref cloudRef) (CloudConfig, error) {
	var cfg CloudConfig
	b, err := r.Cloud.vault.DecryptCloud(ctx, ref.id)
	if err != nil {
		return cfg, err
	}
	defer clear(b)
	if json.Unmarshal(b, &cfg) != nil || cfg.Root() != root || !cfg.valid() {
		return CloudConfig{}, ErrCloudInvalid
	}
	return cfg, nil
}

// SaveCloud tests only listing. A successful probe never creates a directory
// or enables writing to an existing repository. Updates keep identity and root.
func (r *ResticEngine) SaveCloud(ctx context.Context, owner string, cfg CloudConfig, update bool) error {
	if r.Cloud == nil || !cfg.valid() {
		return ErrCloudInvalid
	}
	root := cfg.Root()
	ref, exists := r.cloudRef(root)
	if update {
		if !exists || ref.owner != owner {
			return ErrCloudInvalid
		}
		old, err := r.readCloud(ctx, root, ref)
		if err != nil {
			return err
		}
		if !old.canRotateTo(cfg) {
			return ErrCloudInvalid
		}
	} else {
		for _, other := range r.RcloneRoots {
			name, _, _ := strings.Cut(other, ":")
			if strings.EqualFold(name, cfg.Name) {
				return ErrCloudConflict
			}
		}
		if exists {
			return ErrCloudConflict
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	bin := r.Rclone.Path()
	if bin == "" {
		return ErrCloudProbe
	}
	if cfg.davEndpoint() != nil {
		// Rclone requires an obscured WebDAV password. This is NOT encryption;
		// the resulting config still goes in the encrypted vault.
		cmd := exec.CommandContext(ctx, bin, "obscure", "-")
		cmd.Env = isolatedRcloneEnv(os.Environ())
		cmd.Stdin = strings.NewReader(cfg.Secret + "\n")
		out, err := cmd.Output()
		if err != nil {
			return ErrCloudProbe
		}
		cfg.Secret = strings.TrimSpace(string(out))
		if !cfg.valid() {
			return ErrCloudInvalid
		}
	}
	cmd := exec.CommandContext(ctx, bin, "lsf", "--max-depth", "1", "--retries", "1", "--", root)
	env, err := cfg.environment(ctx, os.Environ())
	if err != nil {
		return err
	}
	cmd.Env = env
	if cmd.Run() != nil {
		return ErrCloudProbe
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	defer clear(b)
	if update {
		_, err = r.Cloud.vault.UpdateCredential(ctx, ref.id, owner, b)
		return err
	}
	err = r.Cloud.vault.WithEnvelopeTx(ctx, func(tx *vault.EnvelopeTx) error {
		// Reserve the alias across users and never redirect an old repository
		// (including detached repositories) to a different remote.
		var used bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM credentials WHERE kind=? AND lower(name) LIKE ?) OR EXISTS(SELECT 1 FROM repositories WHERE lower(locator) LIKE ?)`, vault.CloudKind, cfg.Name+":%", "rclone:"+cfg.Name+":%").Scan(&used); err != nil {
			return err
		}
		if used {
			return ErrCloudConflict
		}
		cred, err := tx.CreateCredential(ctx, owner, root, vault.CloudKind, b)
		if err == nil {
			ref = cloudRef{cred.ID, owner}
		}
		return err
	})
	if err == nil {
		r.Cloud.refs.Store(root, ref)
	}
	return err
}

func (r *ResticEngine) cloudEnv(ctx context.Context, root string, env []string) ([]string, error) {
	if slices.Contains(r.RcloneRoots, root) {
		return env, nil
	}
	ref, ok := r.cloudRef(root)
	if !ok {
		return nil, agent.ErrPathNotAllowed
	}
	cfg, err := r.readCloud(ctx, root, ref)
	if err != nil {
		return nil, err
	}
	return cfg.environment(ctx, env)
}

// Called for every Restic entry point including dump and cross-repository copy.
func (r *ResticEngine) configureCloud(ctx context.Context, cmd *exec.Cmd, repo string) error {
	if !IsRclone(repo) {
		if r.CheckLocalRepo != nil {
			return r.CheckLocalRepo(repo)
		}
		return nil
	}
	if err := r.CheckRemote(repo); err != nil {
		return err
	}
	root := strings.TrimPrefix(repo[:strings.LastIndexByte(repo, '/')], rclonePrefix)
	env, err := r.cloudEnv(ctx, root, cmd.Env)
	if err != nil {
		return err
	}
	cmd.Env = env
	if r.Rclone != nil {
		bin := r.Rclone.Path()
		if bin == "" {
			return ErrCloudProbe
		}
		cmd.Args = slices.Insert(cmd.Args, 1, "-o", "rclone.program="+bin)
	}
	return nil
}
