package model

import (
	"errors"
	"strings"

	"github.com/QuantumNous/new-api/common"

	"gorm.io/gorm"
)

// Provider node lifecycle. Every transition is a conditional update on the
// current status, so concurrent requests and the sweeper cannot race a node
// into an inconsistent state.
//
//	pending  -> enrolled  the deployer redeemed the enrollment token (it may
//	                      redeem it again until its device joins the tailnet)
//	enrolled -> review    the gateway reached a ready engine over the tailnet; a disabled channel exists
//	review   -> active    an administrator approved the node
//	any      -> revoked   the owner or an administrator revoked it (terminal)
const (
	ProviderNodeStatusPending  = 1
	ProviderNodeStatusEnrolled = 2
	ProviderNodeStatusReview   = 3
	ProviderNodeStatusActive   = 4
	ProviderNodeStatusRevoked  = 5
)

var ErrProviderNodeStateChanged = errors.New("provider node state changed")

type ProviderEndpoint struct {
	Type string `json:"type"`
	URL  string `json:"url"`
}

// ProviderNode identifies a contributed machine and its verified routing state.
type ProviderNode struct {
	Endpoint        *ProviderEndpoint `json:"endpoint" gorm:"-"`
	Id              int               `json:"id"`
	UserId          int               `json:"user_id" gorm:"index"`
	Name            string            `json:"name" gorm:"type:varchar(64)"`
	Status          int               `json:"status" gorm:"index"`
	EnrollTokenHash string            `json:"-" gorm:"type:varchar(64);index"` // kept after joining so a replay reports token_used
	EnrollExpiresAt int64             `json:"enroll_expires_at"`
	EnrolledAt      int64             `json:"enrolled_at"`
	HeadscaleKeyId  string            `json:"-" gorm:"type:varchar(32)"` // the pre-auth key most recently issued to this node
	HeadscaleNodeId string            `json:"-" gorm:"type:varchar(32)"` // set once the gateway matched the device that joined with it
	TailnetIp       string            `json:"tailnet_ip" gorm:"type:varchar(64)"`
	EngineKey       string            `json:"-" gorm:"type:text"`              // node_key: sent by the gateway to the node; recoverable like a channel key
	NodeKeyHash     string            `json:"-" gorm:"type:varchar(64);index"` // sha256 of the node_key, to look the node up from /me

	CleanupPending     bool   `json:"-" gorm:"not null;default:false;index"`
	ContractVersion    int    `json:"-" gorm:"not null;default:0"`
	IssuingUntil       int64  `json:"-" gorm:"not null;default:0"`
	DesiredEndpoint    string `json:"-" gorm:"type:varchar(256);not null;default:''"`
	EffectiveEndpoint  string `json:"-" gorm:"type:varchar(256);not null;default:''"`
	EndpointGeneration int64  `json:"-" gorm:"not null;default:0"`
	Models             string `json:"models" gorm:"type:text"` // comma-separated catalog models the last good probe found
	ChannelId          int    `json:"channel_id" gorm:"index"`
	Gpu                string `json:"gpu" gorm:"type:varchar(255)"`
	AgentVersion       string `json:"agent_version" gorm:"type:varchar(32)"`
	Online             bool   `json:"online"`
	ProbeFailures      int    `json:"-"`
	ProbeSuccesses     int    `json:"-"`
	LastOkAt           int64  `json:"last_ok_at"`
	LastError          string `json:"last_error" gorm:"type:varchar(255)"`
	CreatedAt          int64  `json:"created_at"`
	UpdatedAt          int64  `json:"updated_at"`
}

func CreateProviderNode(node *ProviderNode) error {
	now := common.GetTimestamp()
	node.ContractVersion = 1
	node.Status = ProviderNodeStatusPending
	node.CreatedAt, node.UpdatedAt = now, now
	return DB.Create(node).Error
}

// RetireLegacyProviderNodes freezes old-protocol rows before the HTTP server
// starts, even when the provider control plane has no configuration. Remote
// deletion remains durable in cleanup_pending for the elected coordinator.
func RetireLegacyProviderNodes() error {
	var nodes []*ProviderNode
	if err := DB.Where("contract_version = ?", 0).Find(&nodes).Error; err != nil {
		return err
	}
	for _, node := range nodes {
		if err := RevokeProviderNode(node); err != nil && !errors.Is(err, ErrProviderNodeStateChanged) {
			return err
		}
	}
	return nil
}

// CountLiveProviderNodes counts a user's nodes that are not revoked and not
// expired-before-enrollment; it bounds how many nodes one user can hold.
func CountLiveProviderNodes(userId int, now int64) (int64, error) {
	var n int64
	err := DB.Model(&ProviderNode{}).
		Where("user_id = ? AND status <> ?", userId, ProviderNodeStatusRevoked).
		Where("status <> ? OR enroll_expires_at > ?", ProviderNodeStatusPending, now).
		Count(&n).Error
	return n, err
}

func GetProviderNode(id int) (*ProviderNode, error) {
	var node ProviderNode
	err := DB.First(&node, "id = ?", id).Error
	return &node, err
}

func GetUserProviderNode(id, userId int) (*ProviderNode, error) {
	var node ProviderNode
	err := DB.First(&node, "id = ? AND user_id = ?", id, userId).Error
	return &node, err
}

// GetProviderNodeByTokenHash finds the node an enrollment token was issued
// for, in any state; the caller decides whether the token is still usable.
func GetProviderNodeByTokenHash(tokenHash string) (*ProviderNode, error) {
	var node ProviderNode
	err := DB.First(&node, "enroll_token_hash = ?", tokenHash).Error
	return &node, err
}

// GetProviderNodeByKeyHash finds the node a node_key belongs to.
func GetProviderNodeByKeyHash(keyHash string) (*ProviderNode, error) {
	var node ProviderNode
	err := DB.First(&node, "node_key_hash = ?", keyHash).Error
	return &node, err
}

// GetProviderNodeByChannel finds the node behind a provider channel; it is
// how settlement attributes a request to the node that served it.
func GetProviderNodeByChannel(channelId int) (*ProviderNode, error) {
	var node ProviderNode
	err := DB.Select("id", "user_id").First(&node, "channel_id = ?", channelId).Error
	return &node, err
}

func ListProviderNodes(userId int, startIdx, pageSize int) ([]*ProviderNode, int64, error) {
	query := DB.Model(&ProviderNode{})
	if userId > 0 {
		query = query.Where("user_id = ?", userId)
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var nodes []*ProviderNode
	err := query.Order("id desc").Offset(startIdx).Limit(pageSize).Find(&nodes).Error
	return nodes, total, err
}

// ListSweepProviderNodes returns the nodes the sweeper probes: enrolled,
// review and active ones. Their pre-auth keys are the only keys a provider
// device may have joined with; devices with any other key are orphans.
func ListSweepProviderNodes() ([]*ProviderNode, error) {
	var nodes []*ProviderNode
	err := DB.Where("status IN ?", []int{ProviderNodeStatusEnrolled, ProviderNodeStatusReview, ProviderNodeStatusActive}).
		Order("id").Find(&nodes).Error
	return nodes, err
}

// transitionProviderNode applies fields only while the node is still in from.
func transitionProviderNode(tx *gorm.DB, id int, from []int, fields map[string]any) error {
	fields["updated_at"] = common.GetTimestamp()
	result := tx.Model(&ProviderNode{}).Where("id = ? AND status IN ?", id, from).Updates(fields)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrProviderNodeStateChanged
	}
	return nil
}

// RedeemProviderNode records one redemption of the enrollment token: the
// newly issued pre-auth key replaces the previous one. It succeeds only while
// no device has been matched to the node and the key it replaces is still the
// current one, so concurrent redemptions cannot both win.
func RedeemProviderNode(node *ProviderNode, now int64, newKeyId, engineKey, keyHash string, gpu, agentVersion string) error {
	fields := map[string]any{
		"status":           ProviderNodeStatusEnrolled,
		"headscale_key_id": newKeyId,
		"engine_key":       engineKey,
		"node_key_hash":    keyHash,
		"issuing_until":    0,
		"gpu":              gpu,
		"agent_version":    agentVersion,
		"updated_at":       now,
	}
	if node.EnrolledAt == 0 {
		fields["enrolled_at"] = now
	}
	result := DB.Model(&ProviderNode{}).
		Where("id = ? AND status IN ? AND headscale_node_id = '' AND headscale_key_id = ? AND enroll_expires_at > ?",
			node.Id, []int{ProviderNodeStatusPending, ProviderNodeStatusEnrolled}, node.HeadscaleKeyId, now).
		Updates(fields)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrProviderNodeStateChanged
	}
	return nil
}

// Binding a device never changes the engine URL. Only a proved publication can do so.
func SetProviderNodeTailnet(node *ProviderNode, headscaleNodeId, ip string) error {
	result := DB.Model(&ProviderNode{}).
		Where("id = ? AND status <> ? AND headscale_key_id = ?", node.Id, ProviderNodeStatusRevoked, node.HeadscaleKeyId).
		Where("headscale_node_id = '' OR headscale_node_id = ?", headscaleNodeId).
		Updates(map[string]any{"headscale_node_id": headscaleNodeId, "tailnet_ip": ip, "updated_at": common.GetTimestamp()})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrProviderNodeStateChanged
	}
	return nil
}

// ReserveProviderAuthKey persists the latest time at which an uncertain
// create request could leave a valid key in Headscale. A restart must honor it.
func ReserveProviderAuthKey(node *ProviderNode, now, expires int64) error {
	result := DB.Model(&ProviderNode{}).
		Where("id = ? AND contract_version = 1 AND status IN ?", node.Id, []int{ProviderNodeStatusPending, ProviderNodeStatusEnrolled}).
		Where("headscale_node_id = '' AND headscale_key_id = ? AND enroll_expires_at > ? AND issuing_until <= ?", node.HeadscaleKeyId, now, now).
		Update("issuing_until", expires)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrProviderNodeStateChanged
	}
	return nil
}

// StageProviderEndpoint closes routing and invalidates all previous probe
// results before the coordinator changes the Headscale policy.
func StageProviderEndpoint(node *ProviderNode, desired string) error {
	err := DB.Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&ProviderNode{}).Where("id = ? AND endpoint_generation = ? AND status <> ?", node.Id, node.EndpointGeneration, ProviderNodeStatusRevoked).
			Updates(map[string]any{
				"endpoint_generation": node.EndpointGeneration + 1,
				"desired_endpoint":    desired,
				"effective_endpoint":  "",
				"online":              false,
				"models":              "",
				"probe_failures":      0,
				"probe_successes":     0,
				"last_error":          "",
				"last_ok_at":          0,
				"updated_at":          common.GetTimestamp(),
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrProviderNodeStateChanged
		}
		if node.ChannelId == 0 {
			return nil
		}
		if _, err := setProviderChannelStatusTx(tx, node.ChannelId, []int{common.ChannelStatusEnabled}, common.ChannelStatusAutoDisabled); err != nil {
			return err
		}
		if err := tx.Model(&Channel{}).Where("id = ?", node.ChannelId).Updates(map[string]any{"base_url": "", "models": "", "param_override": nil}).Error; err != nil {
			return err
		}
		return tx.Where("channel_id = ?", node.ChannelId).Delete(&Ability{}).Error
	})
	if err == nil && node.ChannelId != 0 {
		BumpSyncTopic(SyncTopicChannels)
	}
	return err
}

func CommitProviderEndpoint(node *ProviderNode) error {
	err := DB.Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&ProviderNode{}).
			Where("id = ? AND endpoint_generation = ?", node.Id, node.EndpointGeneration).
			Where("desired_endpoint = ? AND status <> ?", node.DesiredEndpoint, ProviderNodeStatusRevoked).
			Update("effective_endpoint", node.DesiredEndpoint)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrProviderNodeStateChanged
		}
		if node.ChannelId == 0 {
			return nil
		}
		return tx.Model(&Channel{}).Where("id = ?", node.ChannelId).Update("base_url", node.DesiredEndpoint).Error
	})
	if err == nil && node.ChannelId != 0 {
		BumpSyncTopic(SyncTopicChannels)
	}
	return err
}

// SetProviderNodeModels stores the catalog models the node now serves and,
// when it has a channel, makes the channel offer exactly those models.
func SetProviderNodeModels(node *ProviderNode, models []string, paramOverride string) error {
	joined := strings.Join(models, ",")
	err := DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&ProviderNode{}).Where("id = ?", node.Id).
			Updates(map[string]any{"models": joined, "updated_at": common.GetTimestamp()}).Error; err != nil {
			return err
		}
		if node.ChannelId == 0 {
			return nil
		}
		var channel Channel
		if err := tx.First(&channel, "id = ?", node.ChannelId).Error; err != nil {
			return err
		}
		channel.Models = joined
		channel.ParamOverride = nil
		if paramOverride != "" {
			channel.ParamOverride = &paramOverride
		}
		if err := tx.Model(&Channel{}).Where("id = ?", channel.Id).
			Updates(map[string]any{"models": channel.Models, "param_override": channel.ParamOverride}).Error; err != nil {
			return err
		}
		if len(models) == 0 {
			return tx.Where("channel_id = ?", channel.Id).Delete(&Ability{}).Error
		}
		return channel.UpdateAbilities(tx)
	})
	if err == nil && node.ChannelId != 0 {
		BumpSyncTopic(SyncTopicChannels)
	}
	return err
}

// RecordProviderNodeProbe stores one health probe result. An explicit "not
// ready" answer from the engine counts as enough failures to go offline at
// once; an unreachable node needs consecutive failures.
func RecordProviderNodeProbe(node *ProviderNode, ok, explicit bool, errText string, failuresToOffline int, now int64) error {
	fields := map[string]any{"updated_at": now}
	switch {
	case ok:
		node.ProbeSuccesses++
		node.ProbeFailures = 0
		node.LastOkAt = now
		node.LastError = ""
		fields["last_ok_at"] = now
	case explicit:
		node.ProbeFailures = max(node.ProbeFailures+1, failuresToOffline)
		node.ProbeSuccesses = 0
	default:
		node.ProbeFailures++
		node.ProbeSuccesses = 0
	}
	if !ok {
		if len(errText) > 255 {
			errText = strings.ToValidUTF8(errText[:255], "")
		}
		node.LastError = errText
	}
	fields["probe_successes"] = node.ProbeSuccesses
	fields["probe_failures"] = node.ProbeFailures
	fields["last_error"] = node.LastError
	return DB.Model(&ProviderNode{}).Where("id = ?", node.Id).Updates(fields).Error
}

// SetProviderNodeOnline sets the routed flag; going offline also resets the
// success streak, so coming back needs fresh consecutive good probes.
func SetProviderNodeOnline(node *ProviderNode, online bool) error {
	fields := map[string]any{"online": online, "updated_at": common.GetTimestamp()}
	if !online {
		fields["probe_successes"] = 0
		node.ProbeSuccesses = 0
	}
	node.Online = online
	return DB.Model(&ProviderNode{}).Where("id = ?", node.Id).Updates(fields).Error
}

// PromoteProviderNodeToReview creates the node's channel, disabled, and moves
// the node to review in one transaction.
func PromoteProviderNodeToReview(node *ProviderNode, channel *Channel) error {
	err := DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(channel).Error; err != nil {
			return err
		}
		if err := channel.AddAbilities(tx); err != nil {
			return err
		}
		return transitionProviderNode(tx, node.Id, []int{ProviderNodeStatusEnrolled}, map[string]any{
			"status":     ProviderNodeStatusReview,
			"channel_id": channel.Id,
		})
	})
	if err == nil {
		BumpSyncTopic(SyncTopicChannels)
	}
	return err
}

// setProviderChannelStatusTx moves a provider channel and its abilities to
// `to`, but only from one of the expected statuses. It reads and writes the
// database directly: the in-memory channel cache may not yet hold a channel
// created moments ago.
func setProviderChannelStatusTx(tx *gorm.DB, channelId int, from []int, to int) (bool, error) {
	result := tx.Model(&Channel{}).Where("id = ? AND status IN ?", channelId, from).Update("status", to)
	if result.Error != nil || result.RowsAffected == 0 {
		return false, result.Error
	}
	err := tx.Model(&Ability{}).Where("channel_id = ?", channelId).
		Select("enabled").Update("enabled", to == common.ChannelStatusEnabled).Error
	return err == nil, err
}

func publishProviderChannelStatus(channelId, status int) {
	CacheUpdateChannelStatus(channelId, status)
	BumpSyncTopic(SyncTopicChannels)
}

// SetProviderChannelStatus is setProviderChannelStatusTx in its own
// transaction; other gateway nodes pick the change up through the channel
// sync topic.
func SetProviderChannelStatus(channelId int, from []int, to int) (bool, error) {
	changed := false
	err := DB.Transaction(func(tx *gorm.DB) error {
		var err error
		changed, err = setProviderChannelStatusTx(tx, channelId, from, to)
		return err
	})
	if err != nil || !changed {
		return false, err
	}
	publishProviderChannelStatus(channelId, to)
	return true, nil
}

// GetProviderChannelStatus reads a provider channel's status from the
// database, bypassing the channel cache.
func GetProviderChannelStatus(channelId int) (int, error) {
	var channel Channel
	err := DB.Select("id", "status").First(&channel, "id = ?", channelId).Error
	return channel.Status, err
}

// ApproveProviderNode puts a reviewed node into service and switches its
// channel on in the same transaction: enabled when the node is online,
// otherwise automatically disabled so the sweeper enables it on recovery.
func ApproveProviderNode(id int) error {
	var channelId, status int
	changed := false
	err := DB.Transaction(func(tx *gorm.DB) error {
		var node ProviderNode
		if err := tx.First(&node, "id = ?", id).Error; err != nil {
			return err
		}
		if err := transitionProviderNode(tx, id, []int{ProviderNodeStatusReview}, map[string]any{
			"status": ProviderNodeStatusActive,
		}); err != nil {
			return err
		}
		channelId, status = node.ChannelId, common.ChannelStatusAutoDisabled
		if node.Online {
			status = common.ChannelStatusEnabled
		}
		var err error
		changed, err = setProviderChannelStatusTx(tx, channelId, []int{common.ChannelStatusManuallyDisabled}, status)
		return err
	})
	if err == nil && changed {
		publishProviderChannelStatus(channelId, status)
	}
	return err
}

// RevokeProviderNode is terminal. In one transaction the node is revoked, its
// enrollment token cleared, and its channel disabled by hand so automatic
// recovery never re-enables it. The caller removes the tailnet device.
func RevokeProviderNode(node *ProviderNode) error {
	channelChanged := false
	err := DB.Transaction(func(tx *gorm.DB) error {
		states := []int{ProviderNodeStatusPending, ProviderNodeStatusEnrolled, ProviderNodeStatusReview, ProviderNodeStatusActive}
		fields := map[string]any{
			"status":              ProviderNodeStatusRevoked,
			"cleanup_pending":     true,
			"enroll_token_hash":   "",
			"engine_key":          "",
			"desired_endpoint":    "",
			"effective_endpoint":  "",
			"models":              "",
			"endpoint_generation": gorm.Expr("endpoint_generation + 1"),
			"probe_successes":     0,
			"probe_failures":      0,
			"online":              false,
		}
		if node.ContractVersion == 0 {
			// Include previously revoked legacy rows: they may still have a
			// recoverable channel key and no immutable provider-source marker.
			states = append(states, ProviderNodeStatusRevoked)
			fields["contract_version"] = -1
		}
		if err := transitionProviderNode(tx, node.Id, states, fields); err != nil {
			return err
		}
		if node.ChannelId == 0 {
			return nil
		}
		if node.ContractVersion == 0 {
			// The source marker is create-only on the public Channel model.
			table := tx.NamingStrategy.TableName("Channel")
			if err := tx.Table(table).Where("id = ? AND provider_node_id = 0", node.ChannelId).UpdateColumn("provider_node_id", node.Id).Error; err != nil {
				return err
			}
		}
		if err := tx.Model(&Channel{}).Where("id = ?", node.ChannelId).Updates(map[string]any{"base_url": "", "key": "", "models": "", "param_override": nil}).Error; err != nil {
			return err
		}
		if err := tx.Where("channel_id = ?", node.ChannelId).Delete(&Ability{}).Error; err != nil {
			return err
		}
		var err error
		channelChanged, err = setProviderChannelStatusTx(tx, node.ChannelId,
			[]int{common.ChannelStatusEnabled, common.ChannelStatusAutoDisabled}, common.ChannelStatusManuallyDisabled)
		return err
	})
	if err == nil && node.ChannelId != 0 && (channelChanged || node.ContractVersion == 0) {
		publishProviderChannelStatus(node.ChannelId, common.ChannelStatusManuallyDisabled)
	}
	return err
}

// CompleteRevokedProviderCleanup forgets control-plane IDs together with the
// retry marker, retaining the local node for historical earnings and status.
func CompleteRevokedProviderCleanup(id int) error {
	return DB.Model(&ProviderNode{}).Where("id = ? AND status = ? AND cleanup_pending = ?", id, ProviderNodeStatusRevoked, true).
		Updates(map[string]any{"headscale_key_id": "", "headscale_node_id": "", "cleanup_pending": false}).Error
}
