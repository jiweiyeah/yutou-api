package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupChannelSelectAutoGroupsTest(t *testing.T) *gorm.DB {
	t.Helper()

	originalDB := model.DB
	originalMemoryCacheEnabled := common.MemoryCacheEnabled
	originalRetryTimes := common.RetryTimes
	originalAutoGroups := setting.AutoGroups2JsonString()
	originalUsableGroups := setting.UserUsableGroups2JSONString()
	originalGroupRatios := ratio_setting.GroupRatio2JSONString()
	originalMaxTokenAutoGroups := setting.GetMaxTokenAutoGroups()

	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Channel{}, &model.Ability{}))
	model.DB = db
	common.MemoryCacheEnabled = true
	common.RetryTimes = 0

	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`[]`))
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default","vip":"VIP"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"vip":2}`))
	require.NoError(t, setting.UpdateMaxTokenAutoGroups("2"))

	t.Cleanup(func() {
		model.DB = originalDB
		common.MemoryCacheEnabled = originalMemoryCacheEnabled
		common.RetryTimes = originalRetryTimes
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(originalAutoGroups))
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(originalUsableGroups))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(originalGroupRatios))
		require.NoError(t, setting.UpdateMaxTokenAutoGroups(fmt.Sprintf("%d", originalMaxTokenAutoGroups)))

		if originalMemoryCacheEnabled && originalDB != nil &&
			originalDB.Migrator().HasTable(&model.Channel{}) && originalDB.Migrator().HasTable(&model.Ability{}) {
			model.InitChannelCache()
		}
		sqlDB, err := db.DB()
		if err == nil {
			require.NoError(t, sqlDB.Close())
		}
	})

	return db
}

func createChannelSelectAutoGroupsChannel(t *testing.T, db *gorm.DB, id int, group, modelName string) {
	t.Helper()
	priority := int64(0)
	weight := uint(100)
	require.NoError(t, db.Create(&model.Channel{
		Id:       id,
		Type:     constant.ChannelTypeOpenAI,
		Key:      fmt.Sprintf("key-%d", id),
		Status:   common.ChannelStatusEnabled,
		Name:     fmt.Sprintf("channel-%d", id),
		Weight:   &weight,
		Models:   modelName,
		Group:    group,
		Priority: &priority,
	}).Error)
	require.NoError(t, db.Create(&model.Ability{
		Group:     group,
		Model:     modelName,
		ChannelId: id,
		Enabled:   true,
		Priority:  &priority,
		Weight:    weight,
	}).Error)
}

func TestCacheGetRandomSatisfiedChannelUsesTokenAutoGroupsWhenGlobalAutoIsEmpty(t *testing.T) {
	db := setupChannelSelectAutoGroupsTest(t)
	const modelName = "auto-groups-runtime-model"
	createChannelSelectAutoGroupsChannel(t, db, 2101, "vip", modelName)
	createChannelSelectAutoGroupsChannel(t, db, 2102, "default", modelName)
	model.InitChannelCache()

	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	common.SetContextKey(ctx, constant.ContextKeyUserGroup, "default")
	common.SetContextKey(ctx, constant.ContextKeyTokenAutoGroups, []string{"vip", "default"})
	common.SetContextKey(ctx, constant.ContextKeyTokenCrossGroupRetry, true)

	retry := 0
	param := &RetryParam{
		Ctx:         ctx,
		TokenGroup:  "auto",
		ModelName:   modelName,
		RequestPath: "/v1/chat/completions",
		Retry:       &retry,
	}

	first, selectedGroup, err := CacheGetRandomSatisfiedChannel(param)
	require.NoError(t, err)
	require.NotNil(t, first)
	assert.Equal(t, 2101, first.Id)
	assert.Equal(t, "vip", selectedGroup)
	assert.Equal(t, "vip", common.GetContextKeyString(ctx, constant.ContextKeyAutoGroup))
	assert.Empty(t, setting.GetAutoGroups(), "the selection must not depend on the global Auto list")

	param.IncreaseRetry()
	second, selectedGroup, err := CacheGetRandomSatisfiedChannel(param)
	require.NoError(t, err)
	require.NotNil(t, second)
	assert.Equal(t, 2102, second.Id)
	assert.Equal(t, "default", selectedGroup)
	assert.Equal(t, "default", common.GetContextKeyString(ctx, constant.ContextKeyAutoGroup))
}

// ===== CUSTOM START: gateway_busy retry =====
func TestGatewayBusyRetry(t *testing.T) {
	db := setupChannelSelectAutoGroupsTest(t)
	common.RetryTimes = 3
	createChannelSelectAutoGroupsChannel(t, db, 101, "vip", "solo")
	createChannelSelectAutoGroupsChannel(t, db, 102, "default", "solo")
	createChannelSelectAutoGroupsChannel(t, db, 103, "vip", "shared")
	createChannelSelectAutoGroupsChannel(t, db, 104, "vip", "shared")
	model.InitChannelCache()

	for _, tc := range []struct {
		name, model, after       string
		id, wantID               int
		delay                    time.Duration
		pin, auto, cross, cancel bool
	}{
		{name: "only gateway", model: "solo", id: 101, after: "5", wantID: 101, delay: 5 * time.Second},
		{name: "same priority alternate", model: "shared", id: 103, after: "5", wantID: 104},
		{name: "same channel pin", model: "shared", id: 103, pin: true, after: "2", wantID: 103, delay: 2 * time.Second},
		{name: "auto stays in group without permission", model: "solo", id: 101, auto: true, after: "invalid", wantID: 101, delay: 5 * time.Second},
		{name: "auto allowed failover", model: "solo", id: 101, auto: true, cross: true, wantID: 102},
		{name: "client cancels during wait", model: "solo", id: 101, cancel: true, delay: time.Second},
		{name: "long delay returned to client", model: "solo", id: 101, after: "120"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", nil)
				param := &RetryParam{Ctx: c, TokenGroup: "vip", ModelName: tc.model}
				if tc.pin {
					GetChannelConstraints(c).AddPin(dto.ChannelPin{ChannelId: tc.id, RetryMode: dto.PinRetrySameChannel})
				}
				if tc.auto {
					param.TokenGroup = "auto"
					common.SetContextKey(c, constant.ContextKeyAutoGroup, "vip")
					common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
					common.SetContextKey(c, constant.ContextKeyTokenAutoGroups, []string{"vip", "default"})
					common.SetContextKey(c, constant.ContextKeyTokenCrossGroupRetry, tc.cross)
				}
				resp := &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     http.Header{"Retry-After": {tc.after}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"Gateway busy; retry later","type":"server_error","code":"gateway_busy"}}`)),
				}
				busy := RelayErrorHandler(ctx, resp, false)
				require.Equal(t, "retry", param.DecideAttemptRetry(tc.id, busy).Action)
				param.IncreaseRetry()
				if tc.cancel {
					time.AfterFunc(time.Second, cancel)
				}
				start := time.Now()
				ch, group, err := param.SelectRelayChannel(busy)
				assert.Equal(t, tc.delay, time.Since(start))
				if tc.wantID == 0 {
					require.ErrorIs(t, err, busy)
					assert.Nil(t, ch)
					return
				}
				require.NoError(t, err)
				require.NotNil(t, ch)
				assert.Equal(t, tc.wantID, ch.Id)
				if tc.cross {
					assert.Equal(t, "default", group)
					assert.Equal(t, group, common.GetContextKeyString(c, constant.ContextKeyAutoGroup))
				} else {
					assert.Equal(t, "vip", group)
				}
				assert.Equal(t, "stop", param.DecideAttemptRetry(ch.Id, busy).Action)
				assert.Equal(t, 503, busy.StatusCode)
				if tc.after == "5" {
					assert.Equal(t, 5, types.GetRetryAfterSeconds(busy))
				}
			})
		})
	}
}

func TestGatewayBusyRetryPolicy(t *testing.T) {
	prev := common.RetryTimes
	common.RetryTimes = 3
	t.Cleanup(func() { common.RetryTimes = prev })
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	p := &RetryParam{Ctx: c}
	ordinary := types.WithOpenAIError(types.OpenAIError{Code: "unavailable", Message: "Gateway busy; retry later"}, 503)
	for range 3 {
		require.Equal(t, "retry", p.DecideAttemptRetry(101, ordinary).Action)
		p.IncreaseRetry()
	}
	busy := types.WithOpenAIError(types.OpenAIError{Code: "gateway_busy"}, 503)
	assert.Equal(t, "stop", p.DecideAttemptRetry(101, ordinary).Action)
	assert.Equal(t, "stop", p.DecideAttemptRetry(101, busy).Action)
	p.SetRetry(0)
	otherStatus := types.WithOpenAIError(types.OpenAIError{Code: "gateway_busy"}, 502)
	assert.Equal(t, "retry", p.DecideAttemptRetry(101, otherStatus).Action)
	p.IncreaseRetry()
	assert.Equal(t, "retry", p.DecideAttemptRetry(101, otherStatus).Action)
	c.Writer.WriteHeaderNow()
	assert.Equal(t, "stop", p.DecideAttemptRetry(101, busy).Action)
}

// ===== CUSTOM END =====
