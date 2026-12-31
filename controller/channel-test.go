package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	hostdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relay"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	hosttypes "github.com/QuantumNous/new-api/types"

	"github.com/MoeForge/moego/ojson"
	"github.com/samber/lo"

	"github.com/gin-gonic/gin"
)

type testResult struct {
	context      *gin.Context
	localErr     error
	newAPIError  *types.NewAPIError
	endpointType string
	responseBody []byte
	unsupported  bool
}

func resolveChannelTestEndpoint(channel *model.Channel, modelName string, requestedEndpoint string) (constant.EndpointType, error) {
	requestedEndpoint = strings.TrimSpace(requestedEndpoint)
	if requestedEndpoint != "" && requestedEndpoint != "auto" {
		endpoint := constant.EndpointType(requestedEndpoint)
		if !hostdto.IsSupportedChannelTestEndpoint(endpoint) {
			return "", fmt.Errorf("unsupported channel test endpoint: %s", requestedEndpoint)
		}
		return endpoint, nil
	}

	modelNameLower := strings.ToLower(modelName)
	if channel != nil && channel.Type == constant.ChannelTypeCodex {
		return constant.EndpointTypeOpenAIResponse, nil
	}
	if strings.Contains(modelNameLower, "rerank") {
		return constant.EndpointTypeJinaRerank, nil
	}
	if strings.Contains(modelNameLower, "embedding") || strings.HasPrefix(modelName, "m3e") || strings.Contains(modelName, "bge-") || strings.Contains(modelName, "embed") || (channel != nil && channel.Type == constant.ChannelTypeMokaAI) {
		return constant.EndpointTypeEmbeddings, nil
	}
	if channel != nil && channel.Type == constant.ChannelTypeVolcEngine && strings.Contains(modelNameLower, "seedream") {
		return constant.EndpointTypeImageGeneration, nil
	}
	if strings.Contains(modelNameLower, "codex") {
		return constant.EndpointTypeOpenAIResponse, nil
	}
	return constant.EndpointTypeOpenAI, nil
}

func relayFormatForChannelTestEndpoint(endpoint constant.EndpointType) types.RelayFormat {
	switch endpoint {
	case constant.EndpointTypeOpenAIResponse:
		return types.RelayFormatOpenAIResponses
	case constant.EndpointTypeOpenAIResponseCompact:
		return types.RelayFormatOpenAIResponsesCompaction
	case constant.EndpointTypeAnthropic:
		return types.RelayFormatClaude
	case constant.EndpointTypeGemini:
		return types.RelayFormatGemini
	case constant.EndpointTypeJinaRerank:
		return types.RelayFormatRerank
	case constant.EndpointTypeImageGeneration:
		return types.RelayFormatOpenAIImage
	case constant.EndpointTypeEmbeddings:
		return types.RelayFormatEmbedding
	default:
		return types.RelayFormatOpenAI
	}
}

// providerTestEndpoints are the endpoints a task plugin channel test tries when
// its plugin's relay routes do not serve the default one, in this order.
var providerTestEndpoints = []constant.EndpointType{
	constant.EndpointTypeOpenAI,
	constant.EndpointTypeOpenAIResponse,
	constant.EndpointTypeAnthropic,
	constant.EndpointTypeGemini,
	constant.EndpointTypeEmbeddings,
	constant.EndpointTypeJinaRerank,
	constant.EndpointTypeImageGeneration,
}

// providerTestEndpoint prefers the usual endpoint when available, then the
// first enabled protocol that can probe this specific model.
func providerTestEndpoint(routes dto.AdvancedCustomConfig, requestPath, model string) constant.EndpointType {
	var fallback constant.EndpointType
	for _, endpoint := range providerTestEndpoints {
		info, _ := common.GetDefaultEndpointInfo(endpoint)
		path := strings.ReplaceAll(info.Path, "{model}", model)
		if _, served := routes.MatchPathForModel(path, model); !served {
			continue
		}
		if path == requestPath {
			return endpoint
		}
		if fallback == "" {
			fallback = endpoint
		}
	}
	return fallback
}

func unsupportedChannelTest(c *gin.Context, reason string) testResult {
	return testResult{context: c, localErr: common.NewMessage(reason), unsupported: true}
}

func resolveChannelTestUserID(c *gin.Context) (int, error) {
	if c != nil {
		if userID := c.GetInt("id"); userID > 0 {
			return userID, nil
		}
	}

	var rootUser model.User
	if err := model.DB.Select("id").Where("role = ?", common.RoleRootUser).First(&rootUser).Error; err != nil {
		return 0, fmt.Errorf("failed to resolve channel test user: %w", err)
	}
	if rootUser.Id == 0 {
		return 0, errors.New("failed to resolve channel test user")
	}
	return rootUser.Id, nil
}

func testChannel(ctx context.Context, channel *model.Channel, testUserID int, testModel string, endpointType string, isStream bool, sessionOverrides ...map[string]hostdto.ChannelTestContentOverride) testResult {
	return runChannelTest(ctx, channel, testUserID, testModel, endpointType, isStream, true, sessionOverrides...)
}

func runChannelTest(ctx context.Context, channel *model.Channel, testUserID int, testModel, endpointType string, isStream, manual bool, sessionOverrides ...map[string]hostdto.ChannelTestContentOverride) (result testResult) {
	resolvedEndpointName := ""
	defer func() {
		if result.endpointType == "" {
			result.endpointType = resolvedEndpointName
		}
	}()
	if ctx == nil {
		ctx = context.Background()
	}
	tik := time.Now()
	var unsupportedTestChannelTypes = []int{
		constant.ChannelTypeMidjourney,
		constant.ChannelTypeMidjourneyPlus,
		constant.ChannelTypeSunoAPI,
		constant.ChannelTypeKling,
		constant.ChannelTypeJimeng,
		constant.ChannelTypeDoubaoVideo,
		constant.ChannelTypeVidu,
	}
	// A task plugin channel whose plugin has relay routes tests like an
	// Advanced Custom channel.
	generation := jsplugin.DefaultRegistry.Generation()
	var plugin *jsplugin.LoadedPlugin
	if channel.Type == constant.ChannelTypeTaskPlugin {
		plugin, _ = generation.Get(channel.GetSetting().TaskPluginKey)
	}
	bound := plugin != nil
	w := httptest.NewRecorder()
	defer func() { result.responseBody = w.Body.Bytes() }()
	c, _ := gin.CreateTestContext(w)
	if channel.Type == constant.ChannelTypeTaskPlugin && !bound {
		return unsupportedChannelTest(c, "No supported test endpoint is enabled for this model.")
	}

	testModel = strings.TrimSpace(testModel)
	if testModel == "" {
		if channel.TestModel != nil && *channel.TestModel != "" {
			testModel = strings.TrimSpace(*channel.TestModel)
		} else {
			models := channel.GetModels()
			if len(models) > 0 {
				testModel = strings.TrimSpace(models[0])
			}
			if testModel == "" {
				testModel = "gpt-4o-mini"
			}
		}
	}

	resolvedEndpoint, err := resolveChannelTestEndpoint(channel, testModel, endpointType)
	if err != nil {
		return testResult{localErr: err}
	}
	endpointInfo, _ := common.GetDefaultEndpointInfo(resolvedEndpoint)
	requestPath := strings.ReplaceAll(endpointInfo.Path, "{model}", testModel)
	endpointType = strings.TrimSpace(endpointType)
	autoEndpoint := endpointType == "" || endpointType == "auto"
	// Only automatic Chat probes should follow the relay conversion policy.
	if autoEndpoint && !bound && resolvedEndpoint == constant.EndpointTypeOpenAI &&
		!model_setting.GetGlobalSettings().PassThroughRequestEnabled &&
		service.ShouldChatCompletionsUseResponsesGlobal(channel.Id, channel.Type, testModel) &&
		!channel.GetSetting().PassThroughBodyEnabled {
		resolvedEndpoint = constant.EndpointTypeOpenAIResponse
		requestPath = "/v1/responses"
	}
	// A generic chat relay may accept every string, including a task model.
	// Resolve model-specific routes before trying the provider's fallback.
	var providerRoutes dto.AdvancedCustomConfig
	if bound {
		_, declared, known := model.ResolveTaskPluginModel(generation, testModel, plugin.Meta.Models)
		providerRoutes.Routes = jsplugin.ModelRelayRoutes(plugin.Meta, channel.GetOtherSettings().PluginRoutes, testModel, declared)
		if autoEndpoint {
			endpoint := providerTestEndpoint(providerRoutes, requestPath, testModel)
			task, _ := jsplugin.TaskModelBinding(plugin.Meta, declared)
			if endpoint == "" && known && task {
				if !slices.Contains(imageGenerationModels(plugin.Meta), declared) {
					return unsupportedChannelTest(c, "Channel tests only support synchronous image generation for task endpoints")
				}
				endpoint = constant.EndpointTypeImageGeneration
			}
			resolvedEndpoint = endpoint
		}
		info, ok := common.GetDefaultEndpointInfo(resolvedEndpoint)
		if !ok {
			return unsupportedChannelTest(c, "No supported test endpoint is enabled for this model.")
		}
		requestPath = strings.ReplaceAll(info.Path, "{model}", testModel)
	}
	resolvedEndpointName = string(resolvedEndpoint)
	if isStream && resolvedEndpoint == constant.EndpointTypeGemini {
		requestPath = strings.Replace(requestPath, ":generateContent", ":streamGenerateContent", 1)
	}
	// Resolve the same endpoint and binding as distribution, but keep the
	// administrator's selected channel. Only an image probe can use the task
	// adapter. Do not turn automatic health checks into new task submissions.
	endpoint, matched := middleware.LookupTaskPluginEndpoint(generation, http.MethodPost, requestPath, testModel)
	taskImage := false
	if matched {
		setting := channel.GetSetting()
		for _, candidate := range endpoint.Candidates {
			if !model.ChannelServesTaskPlugin(channel.Type, setting, candidate.Plugin) {
				continue
			}
			if candidate.Protocol != jsplugin.ProtocolOpenAIImage || (!manual && bound) {
				return unsupportedChannelTest(c, "Channel tests only support synchronous image generation for task endpoints")
			}
			endpoint.Plugin, endpoint.Protocol, endpoint.Operation = candidate.Plugin, candidate.Protocol, candidate.Operation
			endpoint.Candidates = []jsplugin.ProtocolBinding{candidate}
			taskImage = true
			break
		}
		if !taskImage {
			c.Set(jsplugin.ContextKeyRelayEndpoint, endpoint)
		}
	}
	if bound && !taskImage {
		if _, ok := providerRoutes.MatchPathForModel(requestPath, testModel); !ok {
			return unsupportedChannelTest(c, "This model does not support the selected endpoint. Choose Auto detect.")
		}
	}
	if lo.Contains(unsupportedTestChannelTypes, channel.Type) && !taskImage {
		channelTypeName := constant.GetChannelTypeName(channel.Type)
		return testResult{
			localErr: fmt.Errorf("%s channel test is not supported", channelTypeName),
		}
	}
	c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, requestPath, nil)

	cache, err := model.GetUserCache(testUserID)
	if err != nil {
		return testResult{
			localErr:    err,
			newAPIError: nil,
		}
	}
	cache.WriteContext(c)
	c.Set("id", testUserID)

	//c.Request.Header.Set("Authorization", "Bearer "+channel.Key)
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("channel", channel.Type)
	c.Set("base_url", channel.GetBaseURL())
	group, _ := model.GetUserGroup(testUserID, false)
	c.Set("group", group)

	newAPIError := middleware.SetupContextForSelectedChannel(c, channel, testModel)
	if newAPIError != nil {
		return testResult{
			context:     c,
			localErr:    newAPIError,
			newAPIError: newAPIError,
		}
	}

	relayFormat := relayFormatForChannelTestEndpoint(resolvedEndpoint)

	var overrides map[string]hostdto.ChannelTestContentOverride
	if len(sessionOverrides) > 0 {
		overrides = sessionOverrides[0]
	}
	request, err := buildChannelTestRequest(testModel, resolvedEndpoint, channel, isStream, overrides)
	if err != nil {
		return testResult{localErr: err}
	}

	if taskImage {
		image, ok := request.(*dto.ImageRequest)
		if !ok {
			return testResult{context: c, localErr: errors.New("The task plugin rejected the channel test request")}
		}
		return testTaskImageChannel(c, channel, testUserID, image, endpoint, tik)
	}
	info, err := relaycommon.GenRelayInfo(c, relayFormat, request, nil)

	if err != nil {
		return testResult{
			context:     c,
			localErr:    err,
			newAPIError: types.NewError(err, types.ErrorCodeGenRelayInfoFailed),
		}
	}

	info.IsChannelTest = true
	info.InitChannelMeta(c)

	err = attachTestBillingRequestInput(info, request)
	if err != nil {
		return testResult{
			context:     c,
			localErr:    err,
			newAPIError: types.NewError(err, types.ErrorCodeJsonMarshalFailed),
		}
	}

	err = helper.ModelMappedHelper(c, info, request)
	if err != nil {
		return testResult{
			context:     c,
			localErr:    err,
			newAPIError: types.NewError(err, types.ErrorCodeChannelModelMappedError),
		}
	}
	if err := helper.ApplyReasoningModelSuffix(c, info, request); err != nil {
		return testResult{
			context:     c,
			localErr:    err,
			newAPIError: types.NewErrorWithStatusCode(err, types.ErrorCodeConvertRequestFailed, http.StatusBadRequest, types.ErrOptionWithSkipRetry()),
		}
	}

	testModel = info.UpstreamModelName
	// 更新请求中的模型名称
	request.SetModelName(testModel)

	// InitChannelMeta resolved the API type, the provider plugin one included.
	apiType := info.ApiType
	if info.RelayMode == relayconstant.RelayModeResponsesCompact &&
		!common.SupportsResponsesCompact(channel.Type, apiType) {
		return testResult{
			context:     c,
			localErr:    fmt.Errorf("responses compaction test is not supported for api type %d", apiType),
			newAPIError: types.NewError(fmt.Errorf("unsupported api type: %d", apiType), types.ErrorCodeInvalidApiType),
		}
	}
	adaptor := relay.GetAdaptor(apiType)
	if adaptor == nil {
		return testResult{
			context:     c,
			localErr:    fmt.Errorf("invalid api type: %d, adaptor is nil", apiType),
			newAPIError: types.NewError(fmt.Errorf("invalid api type: %d, adaptor is nil", apiType), types.ErrorCodeInvalidApiType),
		}
	}

	//// 创建一个用于日志的 info 副本，移除 ApiKey
	//logInfo := info
	//logInfo.ApiKey = ""
	common.SysLog(common.LogText("testing channel %d with model %s , info %+v ", channel.Id, testModel, info.ToString()))

	priceData, err := helper.ModelPriceHelper(c, info, 0, request.GetTokenCountMeta())
	if err != nil {
		return testResult{
			context:     c,
			localErr:    err,
			newAPIError: types.NewError(err, types.ErrorCodeModelPriceError, types.ErrOptionWithStatusCode(http.StatusBadRequest)),
		}
	}

	adaptor.Init(info)

	var convertedRequest any
	// 根据 RelayMode 选择正确的转换函数
	switch info.RelayMode {
	case relayconstant.RelayModeEmbeddings:
		// Embedding 请求 - request 已经是正确的类型
		if embeddingReq, ok := request.(*dto.EmbeddingRequest); ok {
			convertedRequest, err = adaptor.ConvertEmbeddingRequest(c, info, *embeddingReq)
		} else {
			return testResult{
				context:     c,
				localErr:    errors.New("invalid embedding request type"),
				newAPIError: types.NewError(errors.New("invalid embedding request type"), types.ErrorCodeConvertRequestFailed),
			}
		}
	case relayconstant.RelayModeImagesGenerations:
		// 图像生成请求 - request 已经是正确的类型
		if imageReq, ok := request.(*dto.ImageRequest); ok {
			convertedRequest, err = adaptor.ConvertImageRequest(c, info, *imageReq)
		} else {
			return testResult{
				context:     c,
				localErr:    errors.New("invalid image request type"),
				newAPIError: types.NewError(errors.New("invalid image request type"), types.ErrorCodeConvertRequestFailed),
			}
		}
	case relayconstant.RelayModeRerank:
		// Rerank 请求 - request 已经是正确的类型
		if rerankReq, ok := request.(*dto.RerankRequest); ok {
			convertedRequest, err = adaptor.ConvertRerankRequest(c, info.RelayMode, *rerankReq)
		} else {
			return testResult{
				context:     c,
				localErr:    errors.New("invalid rerank request type"),
				newAPIError: types.NewError(errors.New("invalid rerank request type"), types.ErrorCodeConvertRequestFailed),
			}
		}
	case relayconstant.RelayModeResponses:
		// Response 请求 - request 已经是正确的类型
		if responseReq, ok := request.(*dto.OpenAIResponsesRequest); ok {
			convertedRequest, err = adaptor.ConvertOpenAIResponsesRequest(c, info, *responseReq)
		} else {
			return testResult{
				context:     c,
				localErr:    errors.New("invalid response request type"),
				newAPIError: types.NewError(errors.New("invalid response request type"), types.ErrorCodeConvertRequestFailed),
			}
		}
	case relayconstant.RelayModeResponsesCompact:
		// Response compaction request - convert to OpenAIResponsesRequest before adapting
		switch req := request.(type) {
		case *dto.OpenAIResponsesCompactionRequest:
			convertedRequest, err = adaptor.ConvertOpenAIResponsesRequest(c, info, dto.OpenAIResponsesRequest{
				Model:              req.Model,
				Input:              req.Input,
				Instructions:       req.Instructions,
				PreviousResponseID: req.PreviousResponseID,
			})
		case *dto.OpenAIResponsesRequest:
			convertedRequest, err = adaptor.ConvertOpenAIResponsesRequest(c, info, *req)
		default:
			return testResult{
				context:     c,
				localErr:    errors.New("invalid response compaction request type"),
				newAPIError: types.NewError(errors.New("invalid response compaction request type"), types.ErrorCodeConvertRequestFailed),
			}
		}
	default:
		// Chat/Completion 等其他请求类型
		if generalReq, ok := request.(*dto.GeneralOpenAIRequest); ok {
			convertedRequest, err = adaptor.ConvertOpenAIRequest(c, info, generalReq)
		} else {
			return testResult{
				context:     c,
				localErr:    errors.New("invalid general request type"),
				newAPIError: types.NewError(errors.New("invalid general request type"), types.ErrorCodeConvertRequestFailed),
			}
		}
	}

	if err != nil {
		return testResult{
			context:     c,
			localErr:    err,
			newAPIError: types.NewError(err, types.ErrorCodeConvertRequestFailed),
		}
	}
	jsonData, err := common.Marshal(convertedRequest)
	if err != nil {
		return testResult{
			context:     c,
			localErr:    err,
			newAPIError: types.NewError(err, types.ErrorCodeJsonMarshalFailed),
		}
	}

	//jsonData, err = relaycommon.RemoveDisabledFields(jsonData, info.ChannelOtherSettings)
	//if err != nil {
	//	return testResult{
	//		context:     c,
	//		localErr:    err,
	//		newAPIError: types.NewError(err, types.ErrorCodeConvertRequestFailed),
	//	}
	//}

	if len(info.ParamOverride) > 0 {
		jsonData, err = relaycommon.ApplyParamOverrideWithRelayInfo(jsonData, info)
		if err != nil {
			if fixedErr, ok := relaycommon.AsParamOverrideReturnError(err); ok {
				return testResult{
					context:     c,
					localErr:    fixedErr,
					newAPIError: relaycommon.NewAPIErrorFromParamOverride(fixedErr),
				}
			}
			return testResult{
				context:     c,
				localErr:    err,
				newAPIError: types.NewError(err, types.ErrorCodeChannelParamOverrideInvalid),
			}
		}
	}

	requestBody := bytes.NewBuffer(jsonData)
	c.Request.Body = io.NopCloser(bytes.NewBuffer(jsonData))
	resp, err := adaptor.DoRequest(c, info, requestBody)
	if err != nil {
		return testResult{
			context:     c,
			localErr:    err,
			newAPIError: types.NewOpenAIError(err, types.ErrorCodeDoRequestFailed, http.StatusInternalServerError),
		}
	}
	var httpResp *http.Response
	if resp != nil {
		httpResp = resp.(*http.Response)
		if httpResp.StatusCode != http.StatusOK {
			err := service.RelayErrorHandler(c.Request.Context(), httpResp, true)
			common.SysError(common.LogText(
				"channel test bad response: channel_id=%d name=%s type=%d model=%s endpoint_type=%s status=%d err=%v",
				channel.Id,
				channel.Name,
				channel.Type,
				testModel,
				endpointType,
				httpResp.StatusCode,
				err,
			))
			return testResult{
				context:     c,
				localErr:    err,
				newAPIError: types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError),
			}
		}
	}
	usageA, respErr := adaptor.DoResponse(c, httpResp, info)
	if respErr != nil {
		return testResult{
			context:     c,
			localErr:    respErr,
			newAPIError: respErr,
		}
	}
	usage, usageErr := coerceTestUsage(usageA, isStream, info.GetEstimatePromptTokens())
	if usageErr != nil {
		return testResult{
			context:     c,
			localErr:    usageErr,
			newAPIError: types.NewOpenAIError(usageErr, types.ErrorCodeBadResponseBody, http.StatusInternalServerError),
		}
	}
	responseResult := w.Result()
	respBody, err := readTestResponseBody(responseResult.Body, isStream)
	if err != nil {
		return testResult{
			context:     c,
			localErr:    err,
			newAPIError: types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError),
		}
	}
	if bodyErr := validateTestResponseBody(respBody, isStream); bodyErr != nil {
		return testResult{
			context:     c,
			localErr:    bodyErr,
			newAPIError: types.NewOpenAIError(bodyErr, types.ErrorCodeBadResponseBody, http.StatusInternalServerError),
		}
	}
	info.SetEstimatePromptTokens(usage.PromptTokens)

	quota, tieredResult := settleTestQuota(info, priceData, usage)
	tok := time.Now()
	milliseconds := tok.Sub(tik).Milliseconds()
	consumedTime := float64(milliseconds) / 1000.0
	other := buildTestLogOther(c, info, priceData, usage, tieredResult)
	model.RecordConsumeLog(c, testUserID, model.RecordConsumeLogParams{
		ChannelId:        channel.Id,
		PromptTokens:     usage.PromptTokens,
		CompletionTokens: usage.CompletionTokens,
		CachedTokens:     usage.PromptTokensDetails.CachedTokens,
		ModelName:        info.OriginModelName,
		TokenName:        "Model test",
		Quota:            quota,
		Content:          []*common.Message{common.NewMessage("Model test")},
		UseTimeSeconds:   int(consumedTime),
		IsStream:         info.IsStream,
		Group:            info.UsingGroup,
		Other:            other,
	})
	common.SysLog(common.LogText("testing channel #%d, response: \n%s", channel.Id, string(respBody)))
	return testResult{
		context:      c,
		localErr:     nil,
		newAPIError:  nil,
		endpointType: endpointType,
	}
}

// testTaskImageChannel submits one image through the real plugin. Only an
// immediate result can be quoted here: a probe has no persisted task to poll.
func testTaskImageChannel(c *gin.Context, channel *model.Channel, userID int, image *dto.ImageRequest, endpoint jsplugin.PinnedEndpoint, started time.Time) testResult {
	image.Model = endpoint.Model
	// Let the provider choose its supported default resolution.
	image.Size = ""
	body, err := common.Marshal(image)
	if err != nil {
		return testResult{context: c, localErr: err}
	}
	c.Request.Body = io.NopCloser(bytes.NewReader(body))
	c.Request.ContentLength = int64(len(body))
	defer common.CleanupBodyStorage(c)
	c.Set(jsplugin.ContextKeyPinnedEndpoint, endpoint)
	middleware.PrepareTaskPluginEndpoint()(c)
	if c.IsAborted() {
		return testResult{context: c, localErr: errors.New("The task plugin rejected the channel test request")}
	}
	info, err := relaycommon.GenRelayInfo(c, types.RelayFormatTask, nil, nil)
	if err != nil {
		return testResult{context: c, localErr: err, newAPIError: types.NewError(err, types.ErrorCodeGenRelayInfoFailed)}
	}
	info.IsChannelTest = true
	info.Action = c.GetString("task_action")
	result, taskErr := relay.RelayTaskSubmit(c, info)
	if taskErr != nil {
		err = errors.New(taskErr.Message)
		if taskErr.Message == "" {
			err = errors.New(taskErr.Code)
		}
		return testResult{context: c, localErr: err, newAPIError: types.NewError(err, types.ErrorCode(taskErr.Code), types.ErrOptionWithStatusCode(taskErr.StatusCode))}
	}
	if result.Immediate == nil {
		return unsupportedChannelTest(c, "Channel tests only support synchronous image generation for task endpoints")
	}
	if result.Immediate.Status != model.TaskStatusSuccess {
		return testResult{context: c, localErr: errors.New("Image generation failed during the channel test")}
	}
	model.RecordConsumeLog(c, userID, model.RecordConsumeLogParams{
		ChannelId:      channel.Id,
		ModelName:      info.OriginModelName,
		TokenName:      "Model test",
		Quota:          result.Quota,
		Content:        []*common.Message{common.NewMessage("Model test")},
		UseTimeSeconds: int(time.Since(started).Seconds()),
		Group:          info.UsingGroup,
		Other:          service.TaskConsumptionOther(c, info, nil),
	})
	return testResult{context: c}
}

func attachTestBillingRequestInput(info *relaycommon.RelayInfo, request dto.Request) error {
	if info == nil {
		return nil
	}

	input, err := helper.BuildBillingExprRequestInputFromRequest(request, info.RequestHeaders)
	if err != nil {
		return err
	}
	info.BillingRequestInput = &input
	return nil
}

func settleTestQuota(info *relaycommon.RelayInfo, priceData hosttypes.PriceData, usage *dto.Usage) (int, *billingexpr.TieredResult) {
	if usage != nil && info != nil && info.TieredBillingSnapshot != nil {
		isClaudeUsageSemantic := usage.UsageSemantic == "anthropic" || info.GetFinalRequestRelayFormat() == types.RelayFormatClaude
		usedVars := billingexpr.UsedVars(info.TieredBillingSnapshot.ExprString)
		if ok, quota, result := service.TryTieredSettle(info, service.BuildTieredTokenParams(usage, isClaudeUsageSemantic, usedVars)); ok {
			return quota, result
		}
	}

	quota := 0
	if !priceData.UsePrice {
		quota = usage.PromptTokens + int(math.Round(float64(usage.CompletionTokens)*priceData.CompletionRatio))
		quota = int(math.Round(float64(quota) * priceData.ModelRatio))
		if priceData.ModelRatio != 0 && quota <= 0 {
			quota = 1
		}
		return quota, nil
	}

	return int(priceData.ModelPrice * common.QuotaPerUnit), nil
}

func buildTestLogOther(c *gin.Context, info *relaycommon.RelayInfo, priceData hosttypes.PriceData, usage *dto.Usage, tieredResult *billingexpr.TieredResult) *model.LogOther {
	other := service.GenerateTextOtherInfo(c, info, priceData.ModelRatio, priceData.GroupRatioInfo.GroupRatio, priceData.CompletionRatio,
		usage.PromptTokensDetails.CachedTokens, priceData.CacheRatio, priceData.ModelPrice, priceData.GroupRatioInfo.GroupSpecialRatio)
	other.SetPublic("is_channel_test", true)
	if tieredResult != nil {
		service.InjectTieredBillingInfo(other, info, tieredResult)
	}
	return other
}

func coerceTestUsage(usageAny any, isStream bool, estimatePromptTokens int) (*dto.Usage, error) {
	switch u := usageAny.(type) {
	case *dto.Usage:
		return u, nil
	case dto.Usage:
		return &u, nil
	case nil:
		if !isStream {
			return nil, errors.New("usage is nil")
		}
		usage := &dto.Usage{
			PromptTokens: estimatePromptTokens,
		}
		usage.TotalTokens = usage.PromptTokens
		return usage, nil
	default:
		if !isStream {
			return nil, fmt.Errorf("invalid usage type: %T", usageAny)
		}
		usage := &dto.Usage{
			PromptTokens: estimatePromptTokens,
		}
		usage.TotalTokens = usage.PromptTokens
		return usage, nil
	}
}

func readTestResponseBody(body io.ReadCloser, isStream bool) ([]byte, error) {
	defer func() { _ = body.Close() }()
	const maxStreamLogBytes = 8 << 10
	if isStream {
		return io.ReadAll(io.LimitReader(body, maxStreamLogBytes))
	}
	return io.ReadAll(body)
}

func detectErrorFromTestResponseBody(respBody []byte) error {
	b := bytes.TrimSpace(respBody)
	if len(b) == 0 {
		return nil
	}
	if message := detectErrorMessageFromJSONBytes(b); message != "" {
		return fmt.Errorf("upstream error: %s", message)
	}

	for line := range bytes.SplitSeq(b, []byte{'\n'}) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
		if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
			continue
		}
		if message := detectErrorMessageFromJSONBytes(payload); message != "" {
			return fmt.Errorf("upstream error: %s", message)
		}
	}

	return nil
}

func validateStreamTestResponseBody(respBody []byte) error {
	b := bytes.TrimSpace(respBody)
	if len(b) == 0 {
		return errors.New("stream response body is empty")
	}

	for line := range bytes.SplitSeq(b, []byte{'\n'}) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 || !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
		if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
			continue
		}

		return nil
	}

	return errors.New("stream response body does not contain a valid stream event")
}

func validateTestResponseBody(respBody []byte, isStream bool) error {
	if bodyErr := detectErrorFromTestResponseBody(respBody); bodyErr != nil {
		return bodyErr
	}
	if isStream {
		return validateStreamTestResponseBody(respBody)
	}
	return nil
}

func shouldUseStreamForAutomaticChannelTest(channel *model.Channel) bool {
	return channel != nil && channel.Type == constant.ChannelTypeCodex
}

func detectErrorMessageFromJSONBytes(jsonBytes []byte) string {
	if len(jsonBytes) == 0 {
		return ""
	}
	if jsonBytes[0] != '{' && jsonBytes[0] != '[' {
		return ""
	}
	errVal := ojson.GetBytes(jsonBytes, "error")
	if !errVal.Exists() || errVal.Type == ojson.Null {
		return ""
	}

	message := ojson.GetBytes(jsonBytes, "error.message").String()
	if message == "" {
		message = ojson.GetBytes(jsonBytes, "error.error.message").String()
	}
	if message == "" && errVal.Type == ojson.String {
		message = errVal.String()
	}
	if message == "" {
		message = errVal.Raw
	}
	message = strings.TrimSpace(message)
	if message == "" {
		return "upstream returned error payload"
	}
	return message
}

func builtinChannelTestOverrides() map[string]hostdto.ChannelTestContentOverride {
	openAIContent := "hi"
	anthropicContent := "hi"
	geminiContent := "hi"
	responsesContent := "hi"
	compactContent := "hi"
	input := "hello world"
	prompt := "a cute cat"
	query := "What is Deep Learning?"
	return map[string]hostdto.ChannelTestContentOverride{
		string(constant.EndpointTypeOpenAI):                {Content: &openAIContent},
		string(constant.EndpointTypeAnthropic):             {Content: &anthropicContent},
		string(constant.EndpointTypeGemini):                {Content: &geminiContent},
		string(constant.EndpointTypeOpenAIResponse):        {Content: &responsesContent},
		string(constant.EndpointTypeOpenAIResponseCompact): {Content: &compactContent},
		string(constant.EndpointTypeEmbeddings):            {Input: &input},
		string(constant.EndpointTypeImageGeneration):       {Prompt: &prompt},
		string(constant.EndpointTypeJinaRerank): {
			Query:     &query,
			Documents: []string{"Deep Learning is a subset of machine learning.", "Machine learning is a field of artificial intelligence."},
		},
	}
}

func getChannelTestRequestConfig(channel *model.Channel) (hostdto.ChannelTestRequestConfig, error) {
	if channel == nil || strings.TrimSpace(channel.TestRequestConfig) == "" {
		return hostdto.ChannelTestRequestConfig{Version: hostdto.ChannelTestRequestConfigVersion, Overrides: map[string]hostdto.ChannelTestContentOverride{}}, nil
	}
	config := hostdto.ChannelTestRequestConfig{}
	if err := common.UnmarshalJsonStrStrict(channel.TestRequestConfig, &config); err != nil {
		return hostdto.ChannelTestRequestConfig{}, fmt.Errorf("invalid channel test request config: %w", err)
	}
	if err := hostdto.ValidateChannelTestRequestConfig(config, false); err != nil {
		return hostdto.ChannelTestRequestConfig{}, fmt.Errorf("invalid channel test request config: %w", err)
	}
	return config, nil
}

func resolveChannelTestContent(channel *model.Channel, endpoint constant.EndpointType, sessionOverrides map[string]hostdto.ChannelTestContentOverride) (hostdto.ChannelTestContentOverride, error) {
	if sessionOverride, ok := sessionOverrides[string(endpoint)]; ok {
		if err := hostdto.ValidateChannelTestContentOverride(endpoint, sessionOverride, true); err != nil {
			return hostdto.ChannelTestContentOverride{}, err
		}
		if sessionOverride.Mode == "custom" {
			sessionOverride.Mode = ""
			return sessionOverride, nil
		}
		return builtinChannelTestOverrides()[string(endpoint)], nil
	}
	config, err := getChannelTestRequestConfig(channel)
	if err != nil {
		return hostdto.ChannelTestContentOverride{}, err
	}
	if override, ok := config.Overrides[string(endpoint)]; ok {
		return override, nil
	}
	return builtinChannelTestOverrides()[string(endpoint)], nil
}

func buildChannelTestRequest(modelName string, endpoint constant.EndpointType, channel *model.Channel, isStream bool, sessionOverrides map[string]hostdto.ChannelTestContentOverride) (dto.Request, error) {
	override, err := resolveChannelTestContent(channel, endpoint, sessionOverrides)
	if err != nil {
		return nil, err
	}
	switch endpoint {
	case constant.EndpointTypeEmbeddings:
		return &dto.EmbeddingRequest{Model: modelName, Input: []any{*override.Input}}, nil
	case constant.EndpointTypeImageGeneration:
		return &dto.ImageRequest{Model: modelName, Prompt: *override.Prompt, N: lo.ToPtr(uint(1)), Size: "1024x1024"}, nil
	case constant.EndpointTypeJinaRerank:
		documents := make([]any, len(override.Documents))
		for index, document := range override.Documents {
			documents[index] = document
		}
		return &dto.RerankRequest{Model: modelName, Query: *override.Query, Documents: documents, TopN: lo.ToPtr(2)}, nil
	case constant.EndpointTypeOpenAIResponse:
		responsesInput, err := common.Marshal([]map[string]string{{"role": "user", "content": *override.Content}})
		if err != nil {
			return nil, err
		}
		return &dto.OpenAIResponsesRequest{Model: modelName, Input: json.RawMessage(responsesInput), Stream: lo.ToPtr(isStream)}, nil
	case constant.EndpointTypeOpenAIResponseCompact:
		responsesInput, err := common.Marshal([]map[string]string{{"role": "user", "content": *override.Content}})
		if err != nil {
			return nil, err
		}
		return &dto.OpenAIResponsesCompactionRequest{Model: modelName, Input: json.RawMessage(responsesInput)}, nil
	case constant.EndpointTypeAnthropic, constant.EndpointTypeGemini, constant.EndpointTypeOpenAI:
		maxTokens := uint(16)
		if endpoint == constant.EndpointTypeGemini {
			maxTokens = 3000
		}
		req := &dto.GeneralOpenAIRequest{Model: modelName, Stream: lo.ToPtr(isStream), Messages: []dto.Message{{Role: "user", Content: *override.Content}}, MaxTokens: lo.ToPtr(maxTokens)}
		if isStream {
			req.StreamOptions = &dto.StreamOptions{IncludeUsage: true}
		}
		return req, nil
	default:
		return nil, fmt.Errorf("unsupported channel test endpoint: %s", endpoint)
	}
}

func buildTestRequest(modelName string, endpointType string, channel *model.Channel, isStream bool) dto.Request {
	endpoint, err := resolveChannelTestEndpoint(channel, modelName, endpointType)
	if err != nil {
		return nil
	}
	request, err := buildChannelTestRequest(modelName, endpoint, channel, isStream, nil)
	if err != nil {
		return nil
	}
	return request
}

func TestChannel(c *gin.Context) {
	channelId, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		common.ApiError(c, err)
		return
	}
	channel, err := model.CacheGetChannel(channelId)
	if err != nil {
		channel, err = model.GetChannelById(channelId, true)
		if err != nil {
			common.ApiError(c, err)
			return
		}
	}
	//defer func() {
	//	if channel.ChannelInfo.IsMultiKey {
	//		go func() { _ = channel.SaveChannelInfo() }()
	//	}
	//}()
	testModel := c.Query("model")
	endpointType := c.Query("endpoint_type")
	isStream, _ := strconv.ParseBool(c.Query("stream"))
	testUserID, err := resolveChannelTestUserID(c)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	tik := time.Now()
	requestCtx := context.Background()
	if c.Request != nil {
		requestCtx = c.Request.Context()
	}
	result := testChannel(requestCtx, channel, testUserID, testModel, endpointType, isStream)
	if result.localErr != nil {
		writeChannelTestResult(c, result, 0)
		return
	}
	milliseconds := time.Since(tik).Milliseconds()
	go channel.UpdateResponseTime(milliseconds)
	writeChannelTestResult(c, result, float64(milliseconds)/1000)
}

func getChannelForTest(c *gin.Context) (*model.Channel, int, bool) {
	channelID, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		common.ApiError(c, err)
		return nil, 0, false
	}
	channel, err := model.CacheGetChannel(channelID)
	if err != nil {
		channel, err = model.GetChannelById(channelID, true)
		if err != nil {
			common.ApiError(c, err)
			return nil, 0, false
		}
	}
	return channel, channelID, true
}

func writeChannelTestResult(c *gin.Context, result testResult, consumedTime float64) {
	response := gin.H{"success": result.localErr == nil && result.newAPIError == nil, "message": "", "time": consumedTime}
	if len(result.responseBody) > 0 {
		const maxResponseBytes = 64 << 10
		end := min(len(result.responseBody), maxResponseBytes)
		truncated := end < len(result.responseBody)
		if truncated {
			// Keep a complete UTF-8 character at the preview boundary.
			for end > 0 && !utf8.RuneStart(result.responseBody[end]) {
				end--
			}
		}
		response["response_body"] = strings.ToValidUTF8(string(result.responseBody[:end]), "\uFFFD")
		response["response_truncated"] = truncated
	}
	if result.endpointType != "" {
		response["endpoint_type"] = result.endpointType
	}
	if result.localErr != nil {
		response["message"] = common.PublicError(result.localErr).Error()
		if result.unsupported {
			response["error_code"] = "channel_test_unsupported"
			response["message_key"] = response["message"]
		} else if result.newAPIError != nil {
			response["error_code"] = result.newAPIError.GetErrorCode()
		}
		c.JSON(http.StatusOK, response)
		return
	}
	if result.newAPIError != nil {
		response["message"] = common.PublicError(result.newAPIError).Error()
		response["error_code"] = result.newAPIError.GetErrorCode()
	}
	c.JSON(http.StatusOK, response)
}

func TestChannelWithRequest(c *gin.Context) {
	channel, _, ok := getChannelForTest(c)
	if !ok {
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10)
	request := hostdto.ChannelTestRequest{}
	if err := common.DecodeJsonStrict(c.Request.Body, &request); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "invalid channel test request"})
		return
	}
	if err := hostdto.ValidateChannelTestOverrides(request.TestRequestOverrides); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": err.Error()})
		return
	}
	testUserID, err := resolveChannelTestUserID(c)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	tik := time.Now()
	result := testChannel(c.Request.Context(), channel, testUserID, request.Model, request.EndpointType, request.Stream, request.TestRequestOverrides)
	milliseconds := time.Since(tik).Milliseconds()
	if result.localErr == nil && result.newAPIError == nil {
		go channel.UpdateResponseTime(milliseconds)
	}
	writeChannelTestResult(c, result, float64(milliseconds)/1000)
}

func GetChannelTestConfig(c *gin.Context) {
	channel, _, ok := getChannelForTest(c)
	if !ok {
		return
	}
	config, err := getChannelTestRequestConfig(channel)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data": hostdto.ChannelTestConfigPanelData{
			Version:          hostdto.ChannelTestRequestConfigVersion,
			BuiltinOverrides: builtinChannelTestOverrides(),
			Overrides:        config.Overrides,
		},
	})
}

func UpdateChannelTestConfig(c *gin.Context) {
	_, channelID, ok := getChannelForTest(c)
	if !ok {
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10)
	config := hostdto.ChannelTestRequestConfig{}
	if err := common.DecodeJsonStrict(c.Request.Body, &config); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "invalid channel test request config"})
		return
	}
	if err := hostdto.ValidateChannelTestRequestConfig(config, false); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": err.Error()})
		return
	}
	serialized, err := common.Marshal(config)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if err := model.DB.Model(&model.Channel{}).Where("id = ?", channelID).Update("test_request_config", string(serialized)).Error; err != nil {
		common.ApiError(c, err)
		return
	}
	model.InitChannelCache()
	c.JSON(http.StatusOK, gin.H{"success": true, "message": ""})
}

// channelTestSummary records the outcome of one channel test cycle so the
// system task can persist a per-run result for history.
type channelTestSummary struct {
	Tested    int `json:"tested"`
	Succeeded int `json:"succeeded"`
	Failed    int `json:"failed"`
	Disabled  int `json:"disabled"`
	Enabled   int `json:"enabled"`
}

// performChannelTests runs the channel test loop synchronously, honoring ctx
// cancellation so a system-task runner that loses its lease stops promptly. When
// report is non-nil it is called after each channel with (processed, total) so
// the system task can surface progress.
func testChannelForHealthCheck(ctx context.Context, channel *model.Channel, testUserID int, allowDisable bool, disableThreshold int64) channelTestSummary {
	summary := channelTestSummary{}
	isChannelEnabled := channel.Status == common.ChannelStatusEnabled
	tik := time.Now()
	result := runChannelTest(ctx, channel, testUserID, "", "", shouldUseStreamForAutomaticChannelTest(channel), false)
	if result.unsupported {
		return summary
	}
	milliseconds := time.Since(tik).Milliseconds()
	if ctx.Err() != nil {
		return summary
	}

	summary.Tested++

	shouldBanChannel := false
	newAPIError := result.newAPIError
	if newAPIError != nil {
		shouldBanChannel = service.ShouldDisableChannel(result.newAPIError)
	}

	if common.AutomaticDisableChannelEnabled && !shouldBanChannel {
		if milliseconds > disableThreshold {
			// The reason is stored with the channel and sent in the disable
			// notice; no request states a language here.
			err := errors.New(i18n.Translate("", i18n.MsgChannelResponseTimeExceeded, map[string]any{
				"Seconds":   fmt.Sprintf("%.2f", float64(milliseconds)/1000.0),
				"Threshold": fmt.Sprintf("%.2f", float64(disableThreshold)/1000.0),
			}))
			newAPIError = types.NewOpenAIError(err, types.ErrorCodeChannelResponseTimeExceeded, http.StatusRequestTimeout)
			shouldBanChannel = true
		}
	}

	if newAPIError == nil {
		summary.Succeeded++
	} else {
		summary.Failed++
	}

	if allowDisable && isChannelEnabled && shouldBanChannel && channel.GetAutoBan() {
		processChannelError(result.context, *types.NewChannelError(channel.Id, channel.Type, channel.Name, channel.ChannelInfo.IsMultiKey, common.GetContextKeyString(result.context, constant.ContextKeyChannelKey), channel.GetAutoBan()), newAPIError, nil)
		summary.Disabled++
	}

	if result.localErr == nil && !isChannelEnabled && service.ShouldEnableChannel(newAPIError, channel.Status) {
		service.EnableChannel(channel.Id, common.GetContextKeyString(result.context, constant.ContextKeyChannelKey), channel.Name)
		summary.Enabled++
	}

	channel.UpdateResponseTime(milliseconds)
	return summary
}

// runChannelTestWorkers executes independent channel tests with bounded
// concurrency. Results and progress are reduced by the caller goroutine, so
// summary counts and the progress reporter remain serialized.
func runChannelTestWorkers(
	ctx context.Context,
	channels []*model.Channel,
	concurrency int,
	run func(context.Context, *model.Channel) channelTestSummary,
	report func(processed, total int),
) channelTestSummary {
	if ctx == nil {
		ctx = context.Background()
	}
	total := len(channels)
	if report != nil {
		report(0, total)
	}
	if total == 0 {
		return channelTestSummary{}
	}

	workerCount := min(operation_setting.NormalizeChannelTestConcurrency(concurrency), total)
	jobs := make(chan *model.Channel)
	results := make(chan channelTestSummary)

	var workers sync.WaitGroup
	workers.Add(workerCount)
	for range workerCount {
		go func() {
			defer workers.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case channel, ok := <-jobs:
					if !ok {
						return
					}
					if ctx.Err() != nil {
						return
					}

					result := channelTestSummary{}
					if channel != nil && channel.Status != common.ChannelStatusManuallyDisabled {
						result = run(ctx, channel)
					}

					results <- result

					if common.RequestInterval > 0 {
						select {
						case <-ctx.Done():
							return
						case <-time.After(common.RequestInterval):
						}
					}
				}
			}
		}()
	}

	go func() {
		defer close(jobs)
		for _, channel := range channels {
			select {
			case <-ctx.Done():
				return
			case jobs <- channel:
			}
		}
	}()

	go func() {
		workers.Wait()
		close(results)
	}()

	summary := channelTestSummary{}
	processed := 0
	for result := range results {
		summary.Tested += result.Tested
		summary.Succeeded += result.Succeeded
		summary.Failed += result.Failed
		summary.Disabled += result.Disabled
		summary.Enabled += result.Enabled
		processed++
		if report != nil && ctx.Err() == nil {
			report(processed, total)
		}
	}
	return summary
}

// performChannelTests runs channel health checks with the configured bounded
// concurrency and honors cancellation when a system-task runner loses its
// lease.

func performChannelTests(ctx context.Context, channels []*model.Channel, testUserID int, allowDisable bool, concurrency int, report func(processed, total int)) channelTestSummary {
	if ctx == nil {
		ctx = context.Background()
	}
	disableThreshold := int64(common.ChannelDisableThreshold * 1000)
	if disableThreshold == 0 {
		disableThreshold = 10000000 // an impossible value
	}
	return runChannelTestWorkers(
		ctx,
		channels,
		concurrency,
		func(ctx context.Context, channel *model.Channel) channelTestSummary {
			return testChannelForHealthCheck(ctx, channel, testUserID, allowDisable, disableThreshold)
		},
		report,
	)
}

// runChannelTestTask runs one synchronous channel test cycle for the system task
// runner (both the scheduled job and the manual "test all channels" trigger go
// through here). It honors ctx cancellation so a runner that loses its lease
// stops promptly. mode selects the channel set: an empty mode falls back to the
// configured monitor ChannelTestMode (scheduled behavior), while a manual
// trigger passes ChannelTestModeScheduledAll to test every channel. When notify
// is set, the administrators who receive channel notices are notified on
// completion. Cross-instance execution is guarded by the system task per-type
// lock, so no process-local guard is needed.
func runChannelTestTask(ctx context.Context, mode string, notify bool, report func(processed, total int)) (channelTestSummary, error) {
	testUserID, err := resolveChannelTestUserID(nil)
	if err != nil {
		return channelTestSummary{}, err
	}
	channels, err := model.GetAllChannels(0, 0, true, false)
	if err != nil {
		return channelTestSummary{}, err
	}
	if strings.TrimSpace(mode) == "" {
		mode = operation_setting.GetMonitorSetting().ChannelTestMode
	}
	selected := selectChannelsForAutomaticTest(channels, mode)
	allowDisable := mode != operation_setting.ChannelTestModePassiveRecovery
	concurrency := operation_setting.GetMonitorSetting().ChannelTestConcurrency
	summary := performChannelTests(ctx, selected, testUserID, allowDisable, concurrency, report)
	if notify && (ctx == nil || ctx.Err() == nil) {
		service.NotifyChannelWatchers(dto.NotifyTypeChannelTest, func(lang string) (string, string) {
			return i18n.Translate(lang, i18n.MsgChannelTestCompletedSubject), i18n.Translate(lang, i18n.MsgChannelTestCompletedContent)
		})
	}
	return summary, nil
}

func selectChannelsForAutomaticTest(channels []*model.Channel, mode string) []*model.Channel {
	selected := make([]*model.Channel, 0, len(channels))
	for _, channel := range channels {
		if channel.Status == common.ChannelStatusManuallyDisabled {
			continue
		}
		if mode == operation_setting.ChannelTestModeAutoBanOnly && !channel.GetAutoBan() {
			continue
		}
		if mode == operation_setting.ChannelTestModePassiveRecovery && channel.Status != common.ChannelStatusAutoDisabled {
			continue
		}
		selected = append(selected, channel)
	}
	return selected
}

// TestAllChannels enqueues a channel_test system task instead of running the
// test loop inline. If any channel_test task is already active, the manual run is
// rejected so the caller does not mistake a scheduled run for this manual one.
func TestAllChannels(c *gin.Context) {
	task, created, err := service.EnqueueSystemTask(model.SystemTaskTypeChannelTest, channelTestTaskPayload{
		Mode:   operation_setting.ChannelTestModeScheduledAll,
		Notify: true,
	})
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if !created {
		msg := common.NewMessage("A channel test task is already running or queued. Cannot start this manual task")
		common.ApiErrorStatus(c, http.StatusConflict, msg, gin.H{"data": gin.H{
			"task_id": task.TaskID,
			"status":  task.Status,
			"type":    task.Type,
		}})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data": gin.H{
			"task_id": task.TaskID,
			"status":  task.Status,
		},
	})
}
