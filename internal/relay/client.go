package relay

// ClientConfig contains only the selected connection and local authentication.
// It contains no upstream credentials.
type ClientConfig struct {
	BaseURL        string
	LocalKey       string
	RouterProvider string
	Models         []string
}
