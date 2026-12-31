package server

import (
	"context"

	"github.com/cainiaocome/docker-browser/src/internal/cdp"
	"github.com/cainiaocome/docker-browser/src/internal/store"
)

type CDPClient interface {
	Navigate(ctx context.Context, sandbox store.Sandbox, cdpPort int, url string) (map[string]interface{}, error)
	PageScreenshot(ctx context.Context, sandbox store.Sandbox, cdpPort int, imageFormat string, quality int) ([]byte, error)
	ExecuteActions(ctx context.Context, sandbox store.Sandbox, cdpPort int, actions []cdp.Action, continueOnError bool) (cdp.ActionsResult, error)
	RawCommand(ctx context.Context, sandbox store.Sandbox, cdpPort int, method string, params map[string]interface{}) (map[string]interface{}, error)
	BrowserWSURL(ctx context.Context, sandbox store.Sandbox, cdpPort int) (string, error)
}

type defaultCDPClient struct{}

func (defaultCDPClient) Navigate(ctx context.Context, sandbox store.Sandbox, cdpPort int, url string) (map[string]interface{}, error) {
	return cdp.Navigate(ctx, sandbox, cdpPort, url)
}

func (defaultCDPClient) PageScreenshot(ctx context.Context, sandbox store.Sandbox, cdpPort int, imageFormat string, quality int) ([]byte, error) {
	return cdp.PageScreenshot(ctx, sandbox, cdpPort, imageFormat, quality)
}

func (defaultCDPClient) ExecuteActions(ctx context.Context, sandbox store.Sandbox, cdpPort int, actions []cdp.Action, continueOnError bool) (cdp.ActionsResult, error) {
	return cdp.ExecuteActions(ctx, sandbox, cdpPort, actions, continueOnError)
}

func (defaultCDPClient) RawCommand(ctx context.Context, sandbox store.Sandbox, cdpPort int, method string, params map[string]interface{}) (map[string]interface{}, error) {
	return cdp.RawCommand(ctx, sandbox, cdpPort, method, params)
}

func (defaultCDPClient) BrowserWSURL(ctx context.Context, sandbox store.Sandbox, cdpPort int) (string, error) {
	return cdp.BrowserWSURL(ctx, sandbox, cdpPort)
}
