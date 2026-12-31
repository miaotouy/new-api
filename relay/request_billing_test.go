package relay

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Key-routing retries re-price the request after switching group. The retry path
// must retain the request metadata captured by the initial estimate.
func TestPrepareRequestBillingRetainsPricingMetaForRetry(t *testing.T) {
	previousRatios := ratio_setting.ModelRatio2JSONString()
	previousCountToken := constant.CountToken
	constant.CountToken = false
	t.Cleanup(func() {
		constant.CountToken = previousCountToken
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(previousRatios))
	})
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"retry-priced-model":1}`))
	setupRelayChannelDB(t)

	maxTokens := uint(10000)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	info := &relaycommon.RelayInfo{
		OriginModelName: "retry-priced-model",
		RelayFormat:     types.RelayFormatOpenAI,
		Request:         &dto.GeneralOpenAIRequest{Model: "retry-priced-model", MaxTokens: &maxTokens},
	}

	_ = PrepareRequestBilling(c, info)

	require.NotNil(t, info.BillingRequestMeta)
	assert.Equal(t, int(maxTokens), info.BillingRequestMeta.MaxTokens)
}

type recordingBillingSettler struct {
	preConsumed int
}

func (s *recordingBillingSettler) Settle(int) error         { return nil }
func (s *recordingBillingSettler) Refund(*gin.Context)      {}
func (s *recordingBillingSettler) NeedsRefund() bool        { return false }
func (s *recordingBillingSettler) GetPreConsumedQuota() int { return s.preConsumed }
func (s *recordingBillingSettler) ReserveBeforeSubmit(quota int) error {
	return s.Reserve(quota)
}
func (s *recordingBillingSettler) Reserve(targetQuota int) error {
	if targetQuota > s.preConsumed {
		s.preConsumed = targetQuota
	}
	return nil
}

// RefreshRouteBilling reserves estimated input cost for the selected group.
// A cheaper retry retains the reservation until settlement.
func TestRefreshRouteBillingReservesSelectedGroupInputCost(t *testing.T) {
	previousRatios := ratio_setting.ModelRatio2JSONString()
	previousGroupRatios := ratio_setting.GroupRatio2JSONString()
	previousMultiplier := operation_setting.GetQuotaSetting().PreConsumeMultiplier
	operation_setting.GetQuotaSetting().PreConsumeMultiplier = 1
	t.Cleanup(func() {
		operation_setting.GetQuotaSetting().PreConsumeMultiplier = previousMultiplier
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(previousRatios))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(previousGroupRatios))
	})
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"retry-priced-model":1}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"premium":3}`))

	for _, tc := range []struct {
		name      string
		group     string
		maxTokens int
		reserved  int
		want      int
	}{
		{"estimated input", "default", 0, 0, 7},
		{"large output limit", "default", 10000, 0, 7},
		{"more expensive group", "premium", 10000, 7, 21},
		{"cheaper group", "default", 10000, 21, 21},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			common.SetContextKey(c, constant.ContextKeyTokenRoutingConfigured, true)
			common.SetContextKey(c, constant.ContextKeyTokenFailoverEnabled, true)
			settler := &recordingBillingSettler{preConsumed: tc.reserved}
			info := &relaycommon.RelayInfo{
				OriginModelName:    "retry-priced-model",
				UsingGroup:         tc.group,
				Billing:            settler,
				BillingRequestMeta: &types.TokenCountMeta{MaxTokens: tc.maxTokens},
			}
			info.SetEstimatePromptTokens(7)
			require.Nil(t, RefreshRouteBilling(c, info))
			assert.Equal(t, tc.want, settler.preConsumed)
			require.Nil(t, RefreshRouteBilling(c, info))
			assert.Equal(t, tc.want, settler.preConsumed, "re-pricing the same route retains its reservation")
		})
	}
}

// A stream the upstream ends without a single event is refunded only on a
// channel that does not charge such failures, and it is logged even with
// error logs off.
func TestWaiveEmptyStreamFailure(t *testing.T) {
	require.NoError(t, i18n.Init())
	database := setupRelayChannelDB(t)
	require.NoError(t, database.AutoMigrate(&model.Log{}, &model.User{}))
	previousLogDB, previousRedis := model.LOG_DB, common.RedisEnabled
	previousErrorLog, previousTimeout := constant.ErrorLogEnabled, constant.StreamingTimeout
	model.LOG_DB, common.RedisEnabled = database, false
	constant.ErrorLogEnabled, constant.StreamingTimeout = false, 30
	t.Cleanup(func() {
		model.LOG_DB, common.RedisEnabled = previousLogDB, previousRedis
		constant.ErrorLogEnabled, constant.StreamingTimeout = previousErrorLog, previousTimeout
	})

	stream := func(body string, noCharge bool) (*gin.Context, *relaycommon.RelayInfo) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		info := &relaycommon.RelayInfo{IsStream: true, DisablePing: true, ChannelMeta: &relaycommon.ChannelMeta{}}
		info.ChannelSetting.NoChargeEmptyFailure = noCharge
		helper.StreamScannerHandler(c, &http.Response{Body: io.NopCloser(strings.NewReader(body))}, info, func(string, *helper.StreamResult) {})
		return c, info
	}

	t.Run("no-charge channel fails with the upstream message and logs it", func(t *testing.T) {
		c, info := stream(`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`+"\n", true)

		apiErr := WaiveEmptyStreamFailure(c, info)

		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
		assert.Equal(t, types.ErrorCodeEmptyResponse, apiErr.GetErrorCode())
		assert.Contains(t, apiErr.Error(), "Overloaded")
		assert.False(t, types.IsSkipRetryError(apiErr), "nothing reached the client, so another channel may answer")
		service.RecordRelayErrorLog(c, 1, apiErr, info)
		var log model.Log
		require.NoError(t, database.Where("type = ?", model.LogTypeError).Last(&log).Error)
		var other map[string]any
		require.NoError(t, common.UnmarshalJsonStr(log.Other, &other))
		assert.Equal(t, true, other["empty_failure"])
	})

	t.Run("charging channel settles as before with the log marked", func(t *testing.T) {
		c, info := stream("", false)

		assert.Nil(t, WaiveEmptyStreamFailure(c, info))
		other := service.GenerateTextOtherInfo(c, info, 1, 1, 1, 0, 0, 0, 1).Snapshot()
		assert.Equal(t, true, other["empty_failure"])
		assert.Equal(t, "error", other["stream_status"].(map[string]any)["status"])
	})

	t.Run("stream with an event is charged", func(t *testing.T) {
		c, info := stream("data: {\"type\":\"message_start\"}\n", true)

		assert.Nil(t, WaiveEmptyStreamFailure(c, info))
	})

	t.Run("final chunk already sent to the client stops retries", func(t *testing.T) {
		c, info := stream("", true)
		helper.Done(c)

		apiErr := WaiveEmptyStreamFailure(c, info)

		require.NotNil(t, apiErr)
		assert.True(t, types.IsSkipRetryError(apiErr))
	})
}
