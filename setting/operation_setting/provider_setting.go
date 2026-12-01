package operation_setting

import (
	"os"
	"strings"

	"github.com/QuantumNous/new-api/setting/config"
)

// ProviderSetting is the platform-chosen engine profile every provider node
// runs, plus limits for the provider network. Providers do not choose models.
type ProviderSetting struct {
	Enabled         bool     `json:"enabled"`
	Model           string   `json:"model"`          // served and public model name
	EnginePort      int      `json:"engine_port"`    // engine port on the node's loopback, reached over the tailnet
	EngineArgs      []string `json:"engine_args"`    // passed to the engine after model/host/port/name
	ParamOverride   string   `json:"param_override"` // channel param_override JSON, may be empty
	ChannelGroup    string   `json:"channel_group"`  // New API group provider channels serve
	MaxNodesPerUser int      `json:"max_nodes_per_user"`
	EnrollTTLMinute int      `json:"enroll_ttl_minutes"`
}

var providerSetting = ProviderSetting{
	Enabled:         false,
	Model:           "qwen3.5-35b-a3b",
	EnginePort:      18084,
	EngineArgs:      []string{},
	ParamOverride:   `{"chat_template_kwargs":{"enable_thinking":false}}`,
	ChannelGroup:    "default",
	MaxNodesPerUser: 3,
	EnrollTTLMinute: 30,
}

func init() {
	config.GlobalConfig.Register("provider_setting", &providerSetting)
}

func GetProviderSetting() *ProviderSetting {
	return &providerSetting
}

// HeadscaleConfig is deployment configuration from the environment; the API
// key is a secret and is never stored in the options table.
type HeadscaleConfig struct {
	URL         string // Headscale API base reachable from the gateway
	APIKey      string
	User        string // Headscale user id that owns provider pre-auth keys
	LoginServer string // control URL handed to agents; defaults to URL
}

func GetHeadscaleConfig() HeadscaleConfig {
	cfg := HeadscaleConfig{
		URL:         strings.TrimRight(os.Getenv("DIBU_HEADSCALE_URL"), "/"),
		APIKey:      os.Getenv("DIBU_HEADSCALE_API_KEY"),
		User:        os.Getenv("DIBU_HEADSCALE_USER"),
		LoginServer: strings.TrimRight(os.Getenv("DIBU_PROVIDER_LOGIN_SERVER"), "/"),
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
	return providerSetting.Enabled && cfg.URL != "" && cfg.APIKey != "" && cfg.User != "" &&
		providerSetting.Model != "" && providerSetting.EnginePort > 0 && providerSetting.EnginePort < 65536
}
