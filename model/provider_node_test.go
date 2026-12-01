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
				require.NoError(t, db.Migrator().DropTable(&ProviderNode{}, &Channel{}, &Ability{}, &SystemTask{}, &SystemTaskLock{}))
				DB = previousDB
				common.SetMainDatabaseType(previousType)
				initCol()
				require.NoError(t, sqlDB.Close())
			})
			require.NoError(t, db.Migrator().DropTable(&ProviderNode{}, &Channel{}, &Ability{}, &SystemTask{}, &SystemTaskLock{}))
			// Migrating twice proves the schema is stable across restarts.
			for range 2 {
				require.NoError(t, db.AutoMigrate(&ProviderNode{}, &Channel{}, &Ability{}, &SystemTask{}, &SystemTaskLock{}))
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

			_, err = GetPendingProviderNodeByToken("h2", now)
			assert.Error(t, err, "expired token is not found")
			found, err := GetPendingProviderNodeByToken("h1", now)
			require.NoError(t, err)
			assert.Equal(t, pending.Id, found.Id)

			assert.ErrorIs(t, RedeemProviderNode(expired.Id, now, "k", "e", "", ""), ErrProviderNodeStateChanged)
			require.NoError(t, RedeemProviderNode(pending.Id, now, "key-1", "engine-key", "RTX 5090", "0.1.0"))
			assert.ErrorIs(t, RedeemProviderNode(pending.Id, now, "key-2", "other", "", ""), ErrProviderNodeStateChanged,
				"a token redeems exactly once")
			_, err = GetPendingProviderNodeByToken("h1", now)
			assert.Error(t, err, "the token hash is cleared on redemption")

			node, err := GetProviderNode(pending.Id)
			require.NoError(t, err)
			assert.Equal(t, ProviderNodeStatusEnrolled, node.Status)
			assert.Equal(t, "key-1", node.HeadscaleKeyId)
			assert.Equal(t, "engine-key", node.EngineKey)

			assert.ErrorIs(t, ApproveProviderNode(node.Id), ErrProviderNodeStateChanged, "only reviewed nodes can be approved")

			require.NoError(t, SetProviderNodeTailnet(node.Id, "11", "100.64.0.9"))
			baseURL := "http://100.64.0.9:18084"
			channel := &Channel{Type: 1, Key: "engine-key", Status: common.ChannelStatusManuallyDisabled,
				Name: "provider-1", BaseURL: &baseURL, Models: "m", Group: "default"}
			require.NoError(t, PromoteProviderNodeToReview(node, channel))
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

			require.NoError(t, ApproveProviderNode(node.Id))
			node, err = GetProviderNode(node.Id)
			require.NoError(t, err)
			assert.Equal(t, ProviderNodeStatusActive, node.Status)
			assert.Equal(t, channel.Id, node.ChannelId)

			require.NoError(t, RecordProviderNodeProbe(node, false, strings.Repeat("é", 200), now))
			stored, err := GetProviderNode(node.Id)
			require.NoError(t, err)
			assert.Equal(t, 1, stored.ProbeFailures)
			assert.LessOrEqual(t, len(stored.LastError), 255)
			assert.True(t, strings.HasPrefix(stored.LastError, "é"), "error text is clamped without splitting UTF-8")

			sweep, err := ListSweepProviderNodes()
			require.NoError(t, err)
			require.Len(t, sweep, 1, "pending nodes are not swept")
			assert.Equal(t, node.Id, sweep[0].Id)

			require.NoError(t, RevokeProviderNode(node.Id))
			assert.ErrorIs(t, RevokeProviderNode(node.Id), ErrProviderNodeStateChanged, "revocation is terminal")
			sweep, err = ListSweepProviderNodes()
			require.NoError(t, err)
			require.Len(t, sweep, 1, "a revoked node is swept until its device is deleted")
			require.NoError(t, ClearProviderNodeHeadscale(node.Id))
			sweep, err = ListSweepProviderNodes()
			require.NoError(t, err)
			assert.Empty(t, sweep)

			require.NoError(t, RevokeProviderNode(expired.Id), "an expired pending node can still be removed")
			live, err = CountLiveProviderNodes(7, now)
			require.NoError(t, err)
			assert.Equal(t, int64(0), live)
		})
	}
}
