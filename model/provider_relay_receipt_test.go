package model

import (
	"os"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

func TestProviderRelaySettlementDatabaseMatrix(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			var driver gorm.Dialector
			switch dialect {
			case "sqlite":
				driver = sqlite.Open(":memory:")
			case "mysql":
				if os.Getenv("TEST_MYSQL_DSN") == "" {
					t.Skip("TEST_MYSQL_DSN not configured")
				}
				driver = mysql.Open(os.Getenv("TEST_MYSQL_DSN"))
			case "postgres":
				if os.Getenv("TEST_POSTGRES_DSN") == "" {
					t.Skip("TEST_POSTGRES_DSN not configured")
				}
				driver = postgres.Open(os.Getenv("TEST_POSTGRES_DSN"))
			}
			db, err := gorm.Open(driver, &gorm.Config{NamingStrategy: schema.NamingStrategy{TablePrefix: "pr_rcpt_"}})
			require.NoError(t, err)
			conn, err := db.DB()
			require.NoError(t, err)
			if dialect == "sqlite" {
				conn.SetMaxOpenConns(1)
			}
			savedDB, savedLog, savedType, savedReady := DB, LOG_DB, common.MainDatabaseType(), providerRecovered.Load()
			DB, LOG_DB = db, db
			common.SetMainDatabaseType(common.DatabaseType(dialect))
			initCol()
			tables := []any{&User{}, &Token{}, &Channel{}, &ProviderRelayReceipt{}, &Log{}, &ProviderEarning{}, &SubscriptionPlan{}, &UserSubscription{}, &SubscriptionPreConsumeRecord{}}
			t.Cleanup(func() {
				require.NoError(t, db.Migrator().DropTable(tables...))
				DB, LOG_DB = savedDB, savedLog
				common.SetMainDatabaseType(savedType)
				initCol()
				providerRecovered.Store(savedReady)
				require.NoError(t, conn.Close())
			})
			require.NoError(t, db.Migrator().DropTable(tables...))
			require.NoError(t, db.AutoMigrate(tables...))
			require.NoError(t, RecoverProviderRelayReservations())
			channel := Channel{Name: "provider", Key: "test", ProviderNodeID: 8}
			require.NoError(t, db.Create(&channel).Error)
			require.NoError(t, db.Model(&channel).Updates(map[string]any{"tag": "renamed", "provider_node_id": 9}).Error)
			var retagged Channel
			require.NoError(t, db.First(&retagged, channel.Id).Error)
			require.True(t, retagged.IsManagedProvider())
			require.Equal(t, 8, retagged.ProviderNodeID)
			u := User{Username: "customer", Password: "unused", Quota: 1000}
			require.NoError(t, db.Create(&u).Error)
			tok := Token{UserId: u.Id, Key: "test-provider-receipt", RemainQuota: 1000}
			require.NoError(t, db.Create(&tok).Error)
			receipt := func(id string, amount int) *ProviderRelayReceipt {
				return &ProviderRelayReceipt{RequestID: id, ModelName: "catalog-model", BillingModelName: "pricing-alias", OwnerID: 9, NodeID: 8, UserID: u.Id, TokenID: tok.Id, ChannelID: 7, Reserved: amount, Share: .7}
			}
			logFor := func(id string, quota int) *Log {
				return &Log{UserId: u.Id, TokenId: tok.Id, ChannelId: 7, RequestId: id, ModelName: "pricing-alias", Type: LogTypeConsume, Quota: quota, PromptTokens: 4, CompletionTokens: 3, CreatedAt: common.GetTimestamp()}
			}
			settle := func(id string, log *Log, estimated, hasUsage bool) error {
				_, err := SettleProviderRelay(id, log, NewLogOther(), estimated, hasUsage)
				return err
			}
			balances := func(wallet, token, used, requests int) {
				t.Helper()
				var got User
				require.NoError(t, db.First(&got, u.Id).Error)
				require.Equal(t, wallet, got.Quota)
				require.Equal(t, requests, got.RequestCount)
				var gotToken Token
				require.NoError(t, db.First(&gotToken, tok.Id).Error)
				require.Equal(t, token, gotToken.RemainQuota)
				require.Equal(t, used, gotToken.UsedQuota)
			}
			_, err = ReserveProviderRelay(receipt("complete", 80), false)
			require.NoError(t, err)
			_, err = ReserveProviderRelay(receipt("complete", 80), false)
			require.Error(t, err)
			require.NoError(t, IncreaseProviderReservation("complete", 100))
			balances(900, 900, 100, 0)
			mismatch := logFor("complete", 70)
			mismatch.ModelName = "different-price"
			require.Error(t, settle("complete", mismatch, true, true))
			balances(900, 900, 100, 0)
			var wg sync.WaitGroup
			results := make(chan error, 2)
			for range 2 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					results <- settle("complete", logFor("complete", 70), true, true)
				}()
			}
			wg.Wait()
			close(results)
			for err := range results {
				require.NoError(t, err)
			}
			require.NoError(t, RefundProviderRelay("complete"))
			balances(930, 930, 70, 1)
			var entries []ProviderEarning
			require.NoError(t, db.Find(&entries).Error)
			require.Len(t, entries, 1)
			require.Equal(t, "catalog-model", entries[0].ModelName)
			require.Equal(t, 49, entries[0].Quota)
			require.True(t, entries[0].Estimated)
			require.Equal(t, 9, entries[0].UserId)
			var count int64
			require.NoError(t, db.Model(&Log{}).Count(&count).Error)
			require.EqualValues(t, 1, count)
			// Inject an earning uniqueness failure after log/counter updates.
			// Nothing commits, and restart refunds precisely the reservation.
			_, err = ReserveProviderRelay(receipt("failed", 30), false)
			require.NoError(t, err)
			require.NoError(t, db.Create(&ProviderEarning{RequestId: "failed"}).Error)
			require.Error(t, settle("failed", logFor("failed", 60), false, true))
			balances(900, 900, 100, 1)
			require.NoError(t, db.Model(&Log{}).Count(&count).Error)
			require.EqualValues(t, 1, count)
			require.NoError(t, RecoverProviderRelayReservations())
			require.NoError(t, RecoverProviderRelayReservations())
			balances(930, 930, 70, 1)
			plan := SubscriptionPlan{Title: "receipt-plan"}
			require.NoError(t, db.Create(&plan).Error)
			sub := UserSubscription{UserId: u.Id, PlanId: plan.Id, AmountTotal: 500, StartTime: common.GetTimestamp() - 100, EndTime: common.GetTimestamp() + 3600, Status: "active"}
			require.NoError(t, db.Create(&sub).Error)
			_, err = ReserveProviderRelay(receipt("sub", 40), true)
			require.NoError(t, err)
			require.NoError(t, settle("sub", logFor("sub", 55), false, true))
			_, err = ReserveProviderRelay(receipt("sub-restart", 20), true)
			require.NoError(t, err)
			_, err = AdminDeleteUserSubscription(sub.Id)
			require.ErrorContains(t, err, "active provider request")
			require.NoError(t, RecoverProviderRelayReservations())
			var gotSub UserSubscription
			require.NoError(t, db.First(&gotSub, sub.Id).Error)
			require.EqualValues(t, 55, gotSub.AmountUsed)
			balances(930, 875, 125, 2)
			// With 100 units left, an 110-unit successful response can collect 100.
			require.NoError(t, db.Model(&sub).Update("amount_total", 155).Error)
			_, err = ReserveProviderRelay(receipt("sub-limit", 10), true)
			require.NoError(t, err)
			priced := logFor("sub-limit", 110)
			for range 2 {
				charged, err := SettleProviderRelay("sub-limit", priced, NewLogOther(), false, true)
				require.NoError(t, err)
				require.Equal(t, 100, charged)
			}
			require.Error(t, settle("sub-limit", logFor("sub-limit", 100), false, true))
			var record ProviderRelayReceipt
			require.NoError(t, db.First(&record, "request_id = ?", "sub-limit").Error)
			require.Equal(t, 110, record.CalculatedQuota)
			require.Equal(t, 100, record.Actual)
			require.Equal(t, providerSettled, record.State)
			var consumed Log
			require.NoError(t, db.First(&consumed, "request_id = ?", "sub-limit").Error)
			require.Equal(t, 100, consumed.Quota)
			require.Contains(t, consumed.Other, "subscription_limit")
			var earning ProviderEarning
			require.NoError(t, db.First(&earning, "request_id = ?", "sub-limit").Error)
			require.Equal(t, 100, earning.CustomerQuota)
			require.Equal(t, 70, earning.Quota)
			require.NoError(t, db.First(&gotSub, sub.Id).Error)
			require.EqualValues(t, 155, gotSub.AmountUsed)
			require.NoError(t, RefundProviderRelay("sub-limit"))
			balances(930, 775, 225, 3)
			_, err = AdminDeleteUserSubscription(sub.Id)
			require.NoError(t, err)
			var subscriptionCount int64
			require.NoError(t, db.Model(&UserSubscription{}).Where("id = ?", sub.Id).Count(&subscriptionCount).Error)
			require.Zero(t, subscriptionCount)

			common.BatchUpdateEnabled = true
			require.False(t, ProviderBillingReady())
			common.BatchUpdateEnabled = false
			LOG_DB = nil
			require.False(t, ProviderBillingReady())
			_, err = ReserveProviderRelay(receipt("split", 10), false)
			require.Error(t, err)
			balances(930, 775, 225, 3)
		})
	}
}
