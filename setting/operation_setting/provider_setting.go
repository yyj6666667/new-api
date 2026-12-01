package operation_setting

import (
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/setting/config"
)

// ProviderModel is one model the platform accepts from provider nodes. The
// deployer on the provider machine picks one, downloads it and serves it
// under Name; the gateway sells it under the same name.
type ProviderModel struct {
	Name          string `json:"name"`           // public and served model name
	Source        string `json:"source"`         // recommended weights, e.g. "modelscope:Qwen/Qwen3.5-35B-A3B"; informational
	ParamOverride string `json:"param_override"` // channel param_override JSON, may be empty
}

// ProviderSetting configures the provider network and provider earnings.
type ProviderSetting struct {
	Enabled         bool            `json:"enabled"`
	Models          []ProviderModel `json:"models"`
	EnginePortMin   int             `json:"engine_port_min"` // engine ports a node may declare; the tailnet ACL allows exactly this range
	EnginePortMax   int             `json:"engine_port_max"`
	ChannelGroup    string          `json:"channel_group"` // New API group provider channels serve
	MaxNodesPerUser int             `json:"max_nodes_per_user"`
	EnrollTTLMinute int             `json:"enroll_ttl_minutes"`
	RevenueShare    float64         `json:"revenue_share"` // provider's share of what the customer paid, 0..1
}

var providerSetting = ProviderSetting{
	Enabled:         false,
	Models:          []ProviderModel{},
	EnginePortMin:   18080,
	EnginePortMax:   18099,
	ChannelGroup:    "default",
	MaxNodesPerUser: 3,
	EnrollTTLMinute: 30,
	RevenueShare:    0.7,
}

func init() {
	config.GlobalConfig.Register("provider_setting", &providerSetting)
}

func GetProviderSetting() *ProviderSetting {
	return &providerSetting
}

// FindProviderModel returns the catalog entry for name.
func FindProviderModel(name string) (ProviderModel, bool) {
	i := slices.IndexFunc(providerSetting.Models, func(m ProviderModel) bool { return m.Name == name })
	if i < 0 {
		return ProviderModel{}, false
	}
	return providerSetting.Models[i], true
}

// ProviderRevenueShare is the configured share bounded to [0, 1]; anything
// else (including NaN) pays nothing rather than more than the customer paid.
func ProviderRevenueShare() float64 {
	share := providerSetting.RevenueShare
	if !(share >= 0 && share <= 1) {
		return 0
	}
	return share
}

// HeadscaleConfig is deployment configuration from the environment; the API
// key is a secret and is never stored in the options table.
type HeadscaleConfig struct {
	URL         string // Headscale API base reachable from the gateway
	APIKey      string
	User        string // Headscale user id that owns provider pre-auth keys
	LoginServer string // control URL handed to deployers; defaults to URL
	// TailnetProxy is how the gateway reaches node engines. Empty means the
	// gateway host routes the tailnet itself (kernel TUN); otherwise it is the
	// SOCKS5 proxy of a userspace tailscaled, e.g. socks5://127.0.0.1:1055.
	TailnetProxy string
}

func GetHeadscaleConfig() HeadscaleConfig {
	cfg := HeadscaleConfig{
		URL:          strings.TrimRight(os.Getenv("DIBU_HEADSCALE_URL"), "/"),
		APIKey:       os.Getenv("DIBU_HEADSCALE_API_KEY"),
		User:         os.Getenv("DIBU_HEADSCALE_USER"),
		LoginServer:  strings.TrimRight(os.Getenv("DIBU_PROVIDER_LOGIN_SERVER"), "/"),
		TailnetProxy: strings.TrimSpace(os.Getenv("DIBU_PROVIDER_TAILNET_PROXY")),
	}
	if cfg.LoginServer == "" {
		cfg.LoginServer = cfg.URL
	}
	return cfg
}

// ProviderNetworkReady reports whether the provider network is switched on
// and fully configured.
func ProviderNetworkReady() bool {
	cfg := GetHeadscaleConfig()
	if cfg.TailnetProxy != "" {
		if u, err := url.Parse(cfg.TailnetProxy); err != nil || u.Host == "" {
			return false
		}
	}
	return providerSetting.Enabled && cfg.URL != "" && cfg.APIKey != "" && cfg.User != "" &&
		len(providerSetting.Models) > 0 &&
		providerSetting.EnginePortMin > 0 && providerSetting.EnginePortMin <= providerSetting.EnginePortMax &&
		providerSetting.EnginePortMax < 65536
}
