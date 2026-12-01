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
//	pending  -> enrolled  agent redeemed the one-time enrollment token
//	enrolled -> review    the gateway reached a healthy engine over the tailnet; a disabled channel exists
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

// ProviderNode is one GPU machine a user contributes. Everything the gateway
// routes on (tailnet IP, health) is learned by the gateway itself from
// Headscale and its own probes; agent-reported fields are display-only.
type ProviderNode struct {
	Id              int    `json:"id"`
	UserId          int    `json:"user_id" gorm:"index"`
	Name            string `json:"name" gorm:"type:varchar(64)"`
	Status          int    `json:"status" gorm:"index"`
	EnrollTokenHash string `json:"-" gorm:"type:varchar(64);index"`
	EnrollExpiresAt int64  `json:"enroll_expires_at" gorm:"bigint"`
	EnrolledAt      int64  `json:"enrolled_at" gorm:"bigint"`
	HeadscaleKeyId  string `json:"-" gorm:"type:varchar(32)"`
	HeadscaleNodeId string `json:"-" gorm:"type:varchar(32)"`
	TailnetIp       string `json:"tailnet_ip" gorm:"type:varchar(64)"`
	EngineKey       string `json:"-" gorm:"type:text"`
	Model           string `json:"model" gorm:"type:varchar(128)"` // catalog model the deployer declared at enrollment
	EnginePort      int    `json:"engine_port"`                    // engine port on the node, reached over the tailnet
	ChannelId       int    `json:"channel_id" gorm:"index"`
	Gpu             string `json:"gpu" gorm:"type:varchar(255)"`
	AgentVersion    string `json:"agent_version" gorm:"type:varchar(32)"`
	Online          bool   `json:"online"`
	ProbeFailures   int    `json:"-"`
	ProbeSuccesses  int    `json:"-"`
	LastOkAt        int64  `json:"last_ok_at" gorm:"bigint"`
	LastError       string `json:"last_error" gorm:"type:varchar(255)"`
	CreatedAt       int64  `json:"created_at" gorm:"bigint"`
	UpdatedAt       int64  `json:"updated_at" gorm:"bigint"`
}

func CreateProviderNode(node *ProviderNode) error {
	now := common.GetTimestamp()
	node.Status = ProviderNodeStatusPending
	node.CreatedAt, node.UpdatedAt = now, now
	return DB.Create(node).Error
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

// GetPendingProviderNodeByToken finds the unexpired pending node for an
// enrollment token hash. Redemption itself happens in RedeemProviderNode.
func GetPendingProviderNodeByToken(tokenHash string, now int64) (*ProviderNode, error) {
	var node ProviderNode
	err := DB.First(&node, "enroll_token_hash = ? AND status = ? AND enroll_expires_at > ?",
		tokenHash, ProviderNodeStatusPending, now).Error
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

// ListSweepProviderNodes returns the nodes the sweeper acts on: enrolled,
// review and active nodes, plus revoked nodes whose Headscale device is not
// yet deleted.
func ListSweepProviderNodes() ([]*ProviderNode, error) {
	var nodes []*ProviderNode
	err := DB.Where("status IN ? OR (status = ? AND headscale_node_id <> '')",
		[]int{ProviderNodeStatusEnrolled, ProviderNodeStatusReview, ProviderNodeStatusActive},
		ProviderNodeStatusRevoked).Order("id").Find(&nodes).Error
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

// RedeemProviderNode consumes the enrollment token exactly once.
func RedeemProviderNode(id int, now int64, headscaleKeyId, engineKey, modelName string, enginePort int, gpu, agentVersion string) error {
	result := DB.Model(&ProviderNode{}).
		Where("id = ? AND status = ? AND enroll_expires_at > ?", id, ProviderNodeStatusPending, now).
		Updates(map[string]any{
			"status":            ProviderNodeStatusEnrolled,
			"enroll_token_hash": "",
			"enrolled_at":       now,
			"headscale_key_id":  headscaleKeyId,
			"engine_key":        engineKey,
			"model":             modelName,
			"engine_port":       enginePort,
			"gpu":               gpu,
			"agent_version":     agentVersion,
			"updated_at":        now,
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrProviderNodeStateChanged
	}
	return nil
}

// SetProviderNodeTailnet records the Headscale device the gateway matched to
// the node's own pre-auth key.
func SetProviderNodeTailnet(id int, headscaleNodeId, ip string) error {
	return DB.Model(&ProviderNode{}).Where("id = ?", id).Updates(map[string]any{
		"headscale_node_id": headscaleNodeId,
		"tailnet_ip":        ip,
		"updated_at":        common.GetTimestamp(),
	}).Error
}

// ClearProviderNodeHeadscale marks the Headscale device of a revoked node as deleted.
func ClearProviderNodeHeadscale(id int) error {
	return DB.Model(&ProviderNode{}).Where("id = ? AND status = ?", id, ProviderNodeStatusRevoked).
		Updates(map[string]any{"headscale_node_id": "", "updated_at": common.GetTimestamp()}).Error
}

// RecordProviderNodeProbe stores one health probe result and returns the
// updated consecutive counters.
func RecordProviderNodeProbe(node *ProviderNode, ok bool, errText string, now int64) error {
	fields := map[string]any{"updated_at": now}
	if ok {
		node.ProbeSuccesses++
		node.ProbeFailures = 0
		node.LastOkAt = now
		node.LastError = ""
		fields["last_ok_at"] = now
	} else {
		node.ProbeFailures++
		node.ProbeSuccesses = 0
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

func SetProviderNodeOnline(id int, online bool) error {
	return DB.Model(&ProviderNode{}).Where("id = ?", id).
		Updates(map[string]any{"online": online, "updated_at": common.GetTimestamp()}).Error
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

// SetProviderChannelStatus moves a provider node's channel to status `to`,
// but only from one of the expected statuses, writing the row and its
// abilities directly. Unlike UpdateChannelStatus it does not consult the
// in-memory channel cache, which may not hold a channel created moments ago.
// Other nodes pick the change up through the channel sync topic.
func SetProviderChannelStatus(channelId int, from []int, to int) (bool, error) {
	changed := false
	err := DB.Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&Channel{}).Where("id = ? AND status IN ?", channelId, from).Update("status", to)
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		changed = true
		return tx.Model(&Ability{}).Where("channel_id = ?", channelId).
			Select("enabled").Update("enabled", to == common.ChannelStatusEnabled).Error
	})
	if err != nil || !changed {
		return false, err
	}
	CacheUpdateChannelStatus(channelId, to)
	BumpSyncTopic(SyncTopicChannels)
	return true, nil
}

func ApproveProviderNode(id int) error {
	return transitionProviderNode(DB, id, []int{ProviderNodeStatusReview}, map[string]any{
		"status": ProviderNodeStatusActive,
	})
}

// RevokeProviderNode is terminal. The caller disables the channel and deletes
// the Headscale device; the sweeper retries the device deletion.
func RevokeProviderNode(id int) error {
	return transitionProviderNode(DB, id, []int{
		ProviderNodeStatusPending, ProviderNodeStatusEnrolled, ProviderNodeStatusReview, ProviderNodeStatusActive,
	}, map[string]any{
		"status":            ProviderNodeStatusRevoked,
		"enroll_token_hash": "",
		"online":            false,
	})
}
