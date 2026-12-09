package service

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

type mediaSettings struct {
	Revision, ProfileID      int64
	ProxyImages, ProxyVideos bool
	PublicBaseURL            string
}

// Object records reference the immutable location of this profile. Credentials
// can be rotated on that location, including for objects already written there.
type mediaStorageProfile struct {
	ID                                int64
	Backend, Endpoint, Region, Bucket string
	PublicObjectURL                   string
	AccessKey                         string `json:"-"`
	SecretKey                         string `json:"-"`
	PathStyle                         bool
}

type mediaS3View struct {
	Endpoint              string `json:"endpoint"`
	Region                string `json:"region"`
	Bucket                string `json:"bucket"`
	PathStyle             bool   `json:"path_style"`
	CredentialsConfigured bool   `json:"credentials_configured"`
	PublicObjectURL       string `json:"public_object_url"`
}

type mediaSettingsView struct {
	Revision      int64       `json:"revision"`
	ProxyImages   bool        `json:"proxy_images"`
	ProxyVideos   bool        `json:"proxy_videos"`
	PublicBaseURL string      `json:"public_base_url"`
	Backend       string      `json:"backend"`
	S3            mediaS3View `json:"s3"`
}

type mediaS3Change struct {
	Endpoint        string  `json:"endpoint"`
	Region          string  `json:"region"`
	Bucket          string  `json:"bucket"`
	PathStyle       bool    `json:"path_style"`
	AccessKey       string  `json:"access_key"`
	SecretKey       string  `json:"secret_key"`
	PublicObjectURL *string `json:"public_object_url"`
}

type mediaSettingsChange struct {
	Revision      *int64         `json:"revision"`
	ProxyImages   *bool          `json:"proxy_images"`
	ProxyVideos   *bool          `json:"proxy_videos"`
	PublicBaseURL string         `json:"public_base_url"`
	Backend       string         `json:"backend"`
	S3            *mediaS3Change `json:"s3"`
}

func (s *Store) initMediaSettings() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`
	CREATE TABLE IF NOT EXISTS media_storage_profiles (
		id INTEGER PRIMARY KEY,
		backend TEXT NOT NULL CHECK(backend IN ('local','s3')),
		endpoint TEXT NOT NULL DEFAULT '', region TEXT NOT NULL DEFAULT '', bucket TEXT NOT NULL DEFAULT '',
		path_style INTEGER NOT NULL DEFAULT 0, access_key TEXT NOT NULL DEFAULT '', secret_key TEXT NOT NULL DEFAULT '',
		public_object_url TEXT NOT NULL DEFAULT '',
		UNIQUE(backend,endpoint,region,bucket,path_style)
	);
	INSERT OR IGNORE INTO media_storage_profiles(id,backend) VALUES(1,'local');
	CREATE TABLE IF NOT EXISTS media_settings (
		id INTEGER PRIMARY KEY CHECK(id=1), revision INTEGER NOT NULL, profile_id INTEGER NOT NULL REFERENCES media_storage_profiles(id),
		last_s3_id INTEGER REFERENCES media_storage_profiles(id),
		proxy_images INTEGER NOT NULL, proxy_videos INTEGER NOT NULL, public_base_url TEXT NOT NULL DEFAULT ''
	);
	INSERT OR IGNORE INTO media_settings(id,revision,profile_id,proxy_images,proxy_videos) VALUES(1,1,1,0,0);`)
	if err != nil {
		return err
	}
	var hasPublicURL bool
	if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info('media_storage_profiles') WHERE name='public_object_url')").Scan(&hasPublicURL); err != nil {
		return err
	}
	if !hasPublicURL {
		if _, err = tx.Exec("ALTER TABLE media_storage_profiles ADD COLUMN public_object_url TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) mediaSettings(ctx context.Context) (mediaSettings, error) {
	var v mediaSettings
	err := s.db.QueryRowContext(ctx, `SELECT revision,profile_id,proxy_images,proxy_videos,public_base_url FROM media_settings WHERE id=1`).
		Scan(&v.Revision, &v.ProfileID, &v.ProxyImages, &v.ProxyVideos, &v.PublicBaseURL)
	return v, err
}

func readMediaStorageProfile(ctx context.Context, q policyReader, id int64) (mediaStorageProfile, error) {
	var p mediaStorageProfile
	err := q.QueryRowContext(ctx, `SELECT id,backend,endpoint,region,bucket,path_style,access_key,secret_key,public_object_url FROM media_storage_profiles WHERE id=?`, id).
		Scan(&p.ID, &p.Backend, &p.Endpoint, &p.Region, &p.Bucket, &p.PathStyle, &p.AccessKey, &p.SecretKey, &p.PublicObjectURL)
	return p, err
}

func (s *Store) mediaStorageProfile(ctx context.Context, id int64) (mediaStorageProfile, error) {
	return readMediaStorageProfile(ctx, s.db, id)
}

func readMediaSettingsView(ctx context.Context, q policyReader) (mediaSettingsView, error) {
	var v mediaSettingsView
	err := q.QueryRowContext(ctx, `
		SELECT s.revision,s.proxy_images,s.proxy_videos,s.public_base_url,p.backend,
			COALESCE(b.endpoint,''),COALESCE(b.region,''),COALESCE(b.bucket,''),COALESCE(b.path_style,0),
			COALESCE(b.access_key<>'' AND b.secret_key<>'',0),COALESCE(b.public_object_url,'')
		FROM media_settings s JOIN media_storage_profiles p ON p.id=s.profile_id
		LEFT JOIN media_storage_profiles b ON b.id=s.last_s3_id WHERE s.id=1`).
		Scan(&v.Revision, &v.ProxyImages, &v.ProxyVideos, &v.PublicBaseURL, &v.Backend,
			&v.S3.Endpoint, &v.S3.Region, &v.S3.Bucket, &v.S3.PathStyle, &v.S3.CredentialsConfigured, &v.S3.PublicObjectURL)
	return v, err
}

func invalidMediaSetting(message string) error { return &UpstreamError{Status: 400, Message: message} }

func mediaOrigin(raw string) (string, error) {
	invalid := invalidMediaSetting("地址须为 HTTP 或 HTTPS 的域名或 IP，可带端口。")
	if len(raw) > 2048 || strings.ContainsAny(raw, "?#\\") || strings.IndexFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return "", invalid
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || (u.EscapedPath() != "" && u.EscapedPath() != "/") || strings.HasSuffix(u.Host, ":") {
		return "", invalid
	}
	if strings.HasPrefix(u.Host, "[") {
		if ip, e := netip.ParseAddr(u.Hostname()); e != nil || !ip.Is6() || ip.Zone() != "" {
			return "", invalid
		}
	} else if strings.ContainsAny(u.Hostname(), ":[]%") {
		return "", invalid
	}
	if port := u.Port(); port != "" {
		n, e := strconv.ParseUint(port, 10, 16)
		if e != nil || n == 0 {
			return "", invalid
		}
	}
	return u.Scheme + "://" + strings.ToLower(u.Host), nil
}

var mediaBucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
var mediaRegionName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,63}$`)

func saveMediaS3(ctx context.Context, tx *sql.Tx, previousID sql.NullInt64, b mediaS3Change) (int64, error) {
	endpoint, err := mediaOrigin(strings.TrimSpace(b.Endpoint))
	if err != nil {
		return 0, invalidMediaSetting("S3 Endpoint 须为 HTTP 或 HTTPS 的服务地址，例如 https://s3.us-east-1.amazonaws.com。")
	}
	b.Bucket, b.Region = strings.TrimSpace(b.Bucket), strings.TrimSpace(b.Region)
	if !mediaBucketName.MatchString(b.Bucket) || strings.Contains(b.Bucket, "..") || !mediaRegionName.MatchString(b.Region) {
		return 0, invalidMediaSetting("请输入有效的 Bucket 名称和签名区域。")
	}
	var publicURL string
	if b.PublicObjectURL != nil {
		publicURL = strings.TrimSpace(*b.PublicObjectURL)
		if publicURL != "" {
			publicURL, err = mediaOrigin(publicURL)
			if err != nil || !strings.HasPrefix(publicURL, "https://") {
				return 0, invalidMediaSetting("对象存储公网地址须为 Bucket 的 HTTPS 根地址。")
			}
		}
	}
	if previousID.Valid {
		previous, err := readMediaStorageProfile(ctx, tx, previousID.Int64)
		if err != nil {
			return 0, err
		}
		if previous.Endpoint == endpoint && (b.AccessKey == "" || b.SecretKey == "") {
			// Buckets on the same endpoint can have different credentials. When
			// reselecting a destination, keep the credentials originally stored for it.
			access, secret := previous.AccessKey, previous.SecretKey
			err := tx.QueryRowContext(ctx, `SELECT access_key,secret_key FROM media_storage_profiles
				WHERE backend='s3' AND endpoint=? AND region=? AND bucket=? AND path_style=?`,
				endpoint, b.Region, b.Bucket, b.PathStyle).Scan(&access, &secret)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return 0, err
			}
			if b.AccessKey == "" {
				b.AccessKey = access
			}
			if b.SecretKey == "" {
				b.SecretKey = secret
			}
		}
	}
	if b.AccessKey == "" || b.SecretKey == "" || len(b.AccessKey) > 512 || len(b.SecretKey) > 2048 ||
		strings.IndexFunc(b.AccessKey+b.SecretKey, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return 0, invalidMediaSetting("首次设置或更换 Endpoint 时须输入完整的 Access Key ID 和 Secret Access Key。")
	}
	var id int64
	err = tx.QueryRowContext(ctx, `INSERT INTO media_storage_profiles(backend,endpoint,region,bucket,path_style,access_key,secret_key,public_object_url)
		VALUES('s3',?,?,?,?,?,?,?) ON CONFLICT(backend,endpoint,region,bucket,path_style)
		DO UPDATE SET access_key=excluded.access_key, secret_key=excluded.secret_key,
			public_object_url=CASE WHEN ? THEN excluded.public_object_url ELSE public_object_url END RETURNING id`,
		endpoint, b.Region, b.Bucket, b.PathStyle, b.AccessKey, b.SecretKey, publicURL, b.PublicObjectURL != nil).Scan(&id)
	return id, err
}

func (s *Store) updateMediaSettings(ctx context.Context, change mediaSettingsChange) (mediaSettingsView, error) {
	var v mediaSettingsView
	if change.Revision == nil || change.ProxyImages == nil || change.ProxyVideos == nil || (change.Backend != "local" && change.Backend != "s3") {
		return v, invalidMediaSetting("媒体代理配置不完整。")
	}
	base := strings.TrimSpace(change.PublicBaseURL)
	if base != "" {
		var err error
		base, err = mediaOrigin(base)
		if err != nil {
			return v, invalidMediaSetting("分享域名须为可访问网关的 HTTP 或 HTTPS 地址，可带端口。")
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return v, err
	}
	defer tx.Rollback()
	var revision int64
	var lastS3 sql.NullInt64
	if err = tx.QueryRowContext(ctx, "SELECT revision,last_s3_id FROM media_settings WHERE id=1").Scan(&revision, &lastS3); err != nil {
		return v, err
	}
	if revision != *change.Revision {
		return v, ErrRevisionConflict
	}
	profileID := int64(1)
	if change.Backend == "s3" {
		if change.S3 == nil {
			return v, invalidMediaSetting("请填写 S3 对象存储配置。")
		}
		profileID, err = saveMediaS3(ctx, tx, lastS3, *change.S3)
		if err != nil {
			return v, err
		}
		lastS3 = sql.NullInt64{Int64: profileID, Valid: true}
	}
	_, err = tx.ExecContext(ctx, `UPDATE media_settings SET revision=revision+1, profile_id=?,last_s3_id=?,proxy_images=?,proxy_videos=?,public_base_url=? WHERE id=1`,
		profileID, lastS3, *change.ProxyImages, *change.ProxyVideos, base)
	if err != nil {
		return v, err
	}
	v, err = readMediaSettingsView(ctx, tx)
	if err != nil {
		return v, err
	}
	return v, tx.Commit()
}

func (c *console) mediaSettingsRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /admin/api/settings/media", func(w http.ResponseWriter, r *http.Request) {
		v, err := readMediaSettingsView(r.Context(), c.g.store.db)
		c.respond(w, v, err)
	})
	mux.HandleFunc("PUT /admin/api/settings/media", func(w http.ResponseWriter, r *http.Request) {
		var change mediaSettingsChange
		if err := decodeJSON(http.MaxBytesReader(w, r.Body, 16<<10), &change); err != nil {
			apiError(w, 400, "invalid_settings", "媒体代理配置格式无效。")
			return
		}
		v, err := c.g.store.updateMediaSettings(r.Context(), change)
		if err == nil {
			c.audit(r.Context(), "info", "media.storage.updated", "已更新媒体代理和存储设置", "", "")
		}
		var invalid *UpstreamError
		if errors.As(err, &invalid) {
			apiError(w, invalid.Status, "invalid_settings", invalid.Message)
			return
		}
		c.respond(w, v, err)
	})
}
