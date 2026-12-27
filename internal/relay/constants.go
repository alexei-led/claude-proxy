package relay

const (
	mediaJSON         = "application/json"
	mediaSSE          = "text/event-stream"
	roleUser          = "user"
	roleAssistant     = "assistant"
	eventMessageStart = "message_start"
	eventMessageDelta = "message_delta"
	responseMessage   = "message"

	personalProfile     = "personal"
	workProfile         = "work"
	modelsPath          = "/v1/models"
	messagesPath        = "/v1/messages"
	countTokensPath     = "/v1/messages/count_tokens" // #nosec G101 -- Protocol path, not a credential.
	quotaPath           = "/_proxy/quota"
	kindUnknown         = "unknown"
	kindModels          = "models"
	kindQuota           = "quota"
	kindMessages        = "messages"
	kindCountTokens     = "count_tokens"
	invalidRequestError = "invalid_request_error"
	apiError            = "api_error"
	authOAuth           = "oauth_passthrough"
	authBearer          = "bearer"
	authAPIKey          = "x_api_key"
	authNone            = "none"
)
