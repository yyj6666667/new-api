package model

import (
	"os"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

// TestProviderNodeDatabaseMatrix exercises the provider node state machine on
// every supported database: single-use enrollment, expiry, conditional
// transitions, the sweep selection and the channel created on promotion.
func TestProviderNodeDatabaseMatrix(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			var driver gorm.Dialector
			switch dialect {
			case "sqlite":
				driver = sqlite.Open(":memory:")
			case "mysql":
				dsn := strings.TrimSpace(os.Getenv("TEST_MYSQL_DSN"))
				if dsn == "" {
					t.Skip("TEST_MYSQL_DSN not configured")
				}
				driver = mysql.Open(dsn)
			case "postgres":
				dsn := strings.TrimSpace(os.Getenv("TEST_POSTGRES_DSN"))
				if dsn == "" {
					t.Skip("TEST_POSTGRES_DSN not configured")
				}
				driver = postgres.Open(dsn)
			}
			db, err := gorm.Open(driver, &gorm.Config{NamingStrategy: schema.NamingStrategy{TablePrefix: "provider_test_"}})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			sqlDB.SetMaxOpenConns(1)
			previousDB, previousType := DB, common.MainDatabaseType()
			DB = db
			common.SetMainDatabaseType(common.DatabaseType(dialect))
			initCol()
			t.Cleanup(func() {
				require.NoError(t, db.Migrator().DropTable(&ProviderNode{}, &ProviderEarning{}, &User{}, &Channel{}, &Ability{}, &SystemTask{}, &SystemTaskLock{}))
				DB = previousDB
				common.SetMainDatabaseType(previousType)
				initCol()
				require.NoError(t, sqlDB.Close())
			})
			require.NoError(t, db.Migrator().DropTable(&ProviderNode{}, &ProviderEarning{}, &User{}, &Channel{}, &Ability{}, &SystemTask{}, &SystemTaskLock{}))
			// Migrating twice proves the schema is stable across restarts.
			for range 2 {
				require.NoError(t, db.AutoMigrate(&ProviderNode{}, &ProviderEarning{}, &User{}, &Channel{}, &Ability{}, &SystemTask{}, &SystemTaskLock{}))
			}

			var version string
			versionQuery := "SELECT version()"
			if dialect == "sqlite" {
				versionQuery = "SELECT sqlite_version()"
			}
			require.NoError(t, db.Raw(versionQuery).Scan(&version).Error)
			t.Logf("database version: %s", version)

			const now = int64(1_800_000_000)
			pending := &ProviderNode{UserId: 7, Name: "rig", EnrollTokenHash: "h1", EnrollExpiresAt: now + 60}
			require.NoError(t, CreateProviderNode(pending))
			expired := &ProviderNode{UserId: 7, Name: "old", EnrollTokenHash: "h2", EnrollExpiresAt: now - 1}
			require.NoError(t, CreateProviderNode(expired))

			live, err := CountLiveProviderNodes(7, now)
			require.NoError(t, err)
			assert.Equal(t, int64(1), live, "an expired pending node does not count toward the limit")

			found, err := GetProviderNodeByTokenHash("h1")
			require.NoError(t, err)
			assert.Equal(t, pending.Id, found.Id)
			stale := *found

			// A token can be redeemed again until a device joins; each
			// redemption must replace the key it read, so concurrent ones
			// cannot both win, and an expired token never redeems.
			staleExpired, err := GetProviderNodeByTokenHash("h2")
			require.NoError(t, err)
			assert.ErrorIs(t, RedeemProviderNode(staleExpired, now, "k", "e", "eh", "", ""), ErrProviderNodeStateChanged)
			require.NoError(t, RedeemProviderNode(found, now, "key-1", "node-key", "node-key-hash", "RTX 5090", "0.1.0"))
			assert.ErrorIs(t, RedeemProviderNode(&stale, now, "key-x", "other", "oh", "", ""), ErrProviderNodeStateChanged,
				"a redemption that read an outdated key loses")
			node, err := GetProviderNodeByTokenHash("h1")
			require.NoError(t, err, "the token hash is kept so a replay can report token_used")
			require.NoError(t, RedeemProviderNode(node, now, "key-2", "node-key", "node-key-hash", "RTX 5090", "0.1.0"))
			node, err = GetProviderNodeByKeyHash("node-key-hash")
			require.NoError(t, err)
			assert.Equal(t, ProviderNodeStatusEnrolled, node.Status)
			assert.Equal(t, "key-2", node.HeadscaleKeyId)
			assert.Equal(t, "node-key", node.EngineKey)

			assert.Empty(t, node.EffectiveEndpoint)
			assert.Equal(t, now, node.EnrolledAt)

			assert.ErrorIs(t, ApproveProviderNode(node.Id), ErrProviderNodeStateChanged, "only reviewed nodes can be approved")

			require.NoError(t, SetProviderNodeTailnet(node, "11", "100.64.0.9"))
			node.HeadscaleNodeId, node.TailnetIp = "11", "100.64.0.9"
			joined := *node
			assert.ErrorIs(t, RedeemProviderNode(&joined, now, "key-3", "node-key", "node-key-hash", "", ""), ErrProviderNodeStateChanged,
				"no redemption once a device is matched")
			require.NoError(t, SetProviderNodeModels(node, []string{"m"}, ""))
			node.Models = "m"
			baseURL := "http://100.64.0.9:18085"
			channel := &Channel{Type: 1, Key: "node-key", Status: common.ChannelStatusManuallyDisabled,
				Name: "provider-1", BaseURL: &baseURL, Models: node.Models, Group: "default"}
			require.NoError(t, PromoteProviderNodeToReview(node, channel))
			node.ChannelId = channel.Id
			assert.ErrorIs(t, PromoteProviderNodeToReview(node, &Channel{Type: 1, Key: "x", Models: "m", Group: "default"}),
				ErrProviderNodeStateChanged, "a second promotion rolls back its channel")
			var channelCount int64
			require.NoError(t, db.Model(&Channel{}).Count(&channelCount).Error)
			assert.Equal(t, int64(1), channelCount)
			var abilityCount int64
			require.NoError(t, db.Model(&Ability{}).Where("channel_id = ?", channel.Id).Count(&abilityCount).Error)
			assert.Equal(t, int64(1), abilityCount)

			changed, err := SetProviderChannelStatus(channel.Id, []int{common.ChannelStatusEnabled}, common.ChannelStatusAutoDisabled)
			require.NoError(t, err)
			assert.False(t, changed, "a status outside from is left alone")
			changed, err = SetProviderChannelStatus(channel.Id, []int{common.ChannelStatusManuallyDisabled}, common.ChannelStatusEnabled)
			require.NoError(t, err)
			assert.True(t, changed)
			var enabledAbilities int64
			require.NoError(t, db.Model(&Ability{}).Where("channel_id = ? AND enabled = ?", channel.Id, true).Count(&enabledAbilities).Error)
			assert.Equal(t, int64(1), enabledAbilities, "abilities follow the channel")
			changed, err = SetProviderChannelStatus(channel.Id, []int{common.ChannelStatusEnabled}, common.ChannelStatusAutoDisabled)
			require.NoError(t, err)
			assert.True(t, changed)
			require.NoError(t, db.Model(&Ability{}).Where("channel_id = ? AND enabled = ?", channel.Id, true).Count(&enabledAbilities).Error)
			assert.Equal(t, int64(0), enabledAbilities)

			// Headscale observations alone must not move the channel to a new address.
			require.NoError(t, SetProviderNodeTailnet(node, "11", "100.64.0.10"))
			require.NoError(t, SetProviderNodeModels(node, []string{"m", "m2"}, `{"temperature":0}`))
			var stored Channel
			require.NoError(t, db.First(&stored, "id = ?", channel.Id).Error)
			assert.Equal(t, baseURL, *stored.BaseURL)
			assert.Equal(t, "m,m2", stored.Models)
			assert.Equal(t, `{"temperature":0}`, *stored.ParamOverride)
			require.NoError(t, db.Model(&Ability{}).Where("channel_id = ?", channel.Id).Count(&abilityCount).Error)
			assert.Equal(t, int64(2), abilityCount, "one ability per served model")

			// A replacement first empties routing and abilities. An old generation
			// cannot publish again after the new endpoint becomes effective.
			stalePublication := *node
			nextURL := "http://100.64.0.10:18086"
			require.NoError(t, StageProviderEndpoint(node, nextURL))
			node, err = GetProviderNode(node.Id)
			require.NoError(t, err)
			require.Empty(t, node.Models)
			require.Empty(t, node.EffectiveEndpoint)
			require.Equal(t, nextURL, node.DesiredEndpoint)
			require.NoError(t, db.Model(&Ability{}).Where("channel_id = ?", channel.Id).Count(&abilityCount).Error)
			require.Zero(t, abilityCount)
			require.ErrorIs(t, CommitProviderEndpoint(&stalePublication), ErrProviderNodeStateChanged)
			require.NoError(t, CommitProviderEndpoint(node))
			node, err = GetProviderNode(node.Id)
			require.NoError(t, err)
			require.Equal(t, nextURL, node.EffectiveEndpoint)
			require.NoError(t, db.First(&stored, "id = ?", channel.Id).Error)
			require.Equal(t, nextURL, *stored.BaseURL)

			// Approval switches node and channel together: an offline node's
			// channel becomes automatically disabled, its abilities stay off.
			require.NoError(t, db.Model(&Channel{}).Where("id = ?", channel.Id).Update("status", common.ChannelStatusManuallyDisabled).Error)
			require.NoError(t, ApproveProviderNode(node.Id))
			node, err = GetProviderNode(node.Id)
			require.NoError(t, err)
			assert.Equal(t, ProviderNodeStatusActive, node.Status)
			assert.Equal(t, channel.Id, node.ChannelId)
			status, err := GetProviderChannelStatus(channel.Id)
			require.NoError(t, err)
			assert.Equal(t, common.ChannelStatusAutoDisabled, status)

			// Settlement finds the node behind the channel; other channels have none.
			owner, err := GetProviderNodeByChannel(channel.Id)
			require.NoError(t, err)
			assert.Equal(t, node.Id, owner.Id)
			assert.Equal(t, 7, owner.UserId)
			_, err = GetProviderNodeByChannel(channel.Id + 1000)
			assert.ErrorIs(t, err, gorm.ErrRecordNotFound)

			// Ledger: one entry per request id, totals and grouping.
			provider := &User{Username: "rigowner", Password: "x", AffCode: "aff-rigowner"}
			require.NoError(t, db.Create(provider).Error)
			entry := func(requestId string, userId, nodeId, quota, customerQuota int, at int64) *ProviderEarning {
				return &ProviderEarning{RequestId: requestId, UserId: userId, NodeId: nodeId, ChannelId: channel.Id,
					ModelName: "m", PromptTokens: 10, CompletionTokens: 5, CustomerQuota: customerQuota, Quota: quota, CreatedAt: at}
			}
			require.NoError(t, CreateProviderEarning(entry("req-1", provider.Id, node.Id, 70, 100, now-86400)))
			require.NoError(t, CreateProviderEarning(entry("req-2", provider.Id, node.Id, 35, 50, now)))
			require.NoError(t, CreateProviderEarning(entry("req-2", provider.Id, node.Id, 35, 50, now)), "a repeated request id is a no-op")
			require.NoError(t, CreateProviderEarning(entry("req-3", provider.Id, node.Id+1, 7, 10, now)))
			require.NoError(t, CreateProviderEarning(entry("req-4", provider.Id+1, 99, 700, 1000, now)))

			all, err := SumProviderEarnings(provider.Id, 0)
			require.NoError(t, err)
			assert.Equal(t, ProviderEarningTotals{Quota: 112, CustomerQuota: 160, Requests: 3, Tokens: 45}, all)
			today, err := SumProviderEarnings(provider.Id, now)
			require.NoError(t, err)
			assert.Equal(t, ProviderEarningTotals{Quota: 42, CustomerQuota: 60, Requests: 2, Tokens: 30}, today)
			none, err := SumProviderEarnings(provider.Id+5, 0)
			require.NoError(t, err)
			assert.Equal(t, ProviderEarningTotals{}, none, "a provider without entries totals zero")
			platform, err := SumProviderEarnings(0, 0)
			require.NoError(t, err)
			assert.Equal(t, int64(812), platform.Quota)

			byNode, err := SumProviderEarningsByNode(provider.Id)
			require.NoError(t, err)
			nodeQuota := map[int]int64{}
			for _, g := range byNode {
				nodeQuota[g.Id] = g.Quota
			}
			assert.Equal(t, map[int]int64{node.Id: 105, node.Id + 1: 7}, nodeQuota)

			earners, earnerCount, err := SumProviderEarningsByUser(0, 0, 10)
			require.NoError(t, err)
			assert.Equal(t, int64(2), earnerCount)
			require.Len(t, earners, 2)
			assert.Equal(t, provider.Id+1, earners[0].Id, "largest earner first")
			assert.Equal(t, int64(112), earners[1].Quota)
			names, err := GetProviderEarnerNames([]int{provider.Id, provider.Id + 1})
			require.NoError(t, err)
			assert.Equal(t, map[int]string{provider.Id: "rigowner"}, names)

			entries, entryCount, err := ListProviderEarnings(provider.Id, 0, 2)
			require.NoError(t, err)
			assert.Equal(t, int64(3), entryCount)
			require.Len(t, entries, 2)
			assert.Equal(t, "req-3", entries[0].RequestId, "newest first")

			require.NoError(t, RecordProviderNodeProbe(node, false, false, strings.Repeat("é", 200), 3, now))
			probed, err := GetProviderNode(node.Id)
			require.NoError(t, err)
			assert.Equal(t, 1, probed.ProbeFailures, "an unreachable node counts one failure")
			assert.LessOrEqual(t, len(probed.LastError), 255)
			assert.True(t, strings.HasPrefix(probed.LastError, "é"), "error text is clamped without splitting UTF-8")
			require.NoError(t, RecordProviderNodeProbe(node, false, true, "engine not ready: draining", 3, now))
			probed, err = GetProviderNode(node.Id)
			require.NoError(t, err)
			assert.Equal(t, 3, probed.ProbeFailures, "an explicit not-ready answer is enough to go offline")

			sweep, err := ListSweepProviderNodes()
			require.NoError(t, err)
			require.Len(t, sweep, 1, "pending nodes are not swept")
			assert.Equal(t, node.Id, sweep[0].Id)

			// Revocation is atomic: node revoked, token cleared, channel off by hand.
			require.NoError(t, db.Model(&Channel{}).Where("id = ?", channel.Id).Update("status", common.ChannelStatusEnabled).Error)
			require.NoError(t, CompleteRevokedProviderCleanup(node.Id))
			active, err := GetProviderNode(node.Id)
			require.NoError(t, err)
			require.Equal(t, "key-2", active.HeadscaleKeyId)
			require.Equal(t, "11", active.HeadscaleNodeId)
			require.NoError(t, RevokeProviderNode(node))
			assert.ErrorIs(t, RevokeProviderNode(node), ErrProviderNodeStateChanged, "revocation is terminal")
			require.NoError(t, CompleteRevokedProviderCleanup(node.Id))
			status, err = GetProviderChannelStatus(channel.Id)
			require.NoError(t, err)
			assert.Equal(t, common.ChannelStatusManuallyDisabled, status)
			require.NoError(t, db.Model(&Ability{}).Where("channel_id = ? AND enabled = ?", channel.Id, true).Count(&enabledAbilities).Error)
			assert.Equal(t, int64(0), enabledAbilities)
			_, err = GetProviderNodeByTokenHash("h1")
			assert.ErrorIs(t, err, gorm.ErrRecordNotFound, "a revoked node's token is gone")
			removed, err := GetProviderNodeByKeyHash("node-key-hash")
			require.NoError(t, err, "the node_key still finds the node to report removed")
			assert.Equal(t, ProviderNodeStatusRevoked, removed.Status)
			require.False(t, removed.CleanupPending)
			require.Empty(t, removed.HeadscaleKeyId)
			require.Empty(t, removed.HeadscaleNodeId)
			require.Equal(t, node.Id, removed.Id)
			require.Equal(t, channel.Id, removed.ChannelId)
			historicalEarnings, err := SumProviderEarningsByNode(provider.Id)
			require.NoError(t, err)
			require.ElementsMatch(t, byNode, historicalEarnings)
			sweep, err = ListSweepProviderNodes()
			require.NoError(t, err)
			assert.Empty(t, sweep, "revoked nodes are not swept; their devices are orphans")

			require.NoError(t, RevokeProviderNode(expired), "an expired pending node can still be removed")
			live, err = CountLiveProviderNodes(7, now)
			require.NoError(t, err)
			assert.Equal(t, int64(0), live)
		})
	}
}
