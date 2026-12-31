package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"unicode/utf8"

	"github.com/cainiaocome/docker-browser/src/internal/cdp"
	"github.com/cainiaocome/docker-browser/src/internal/manager"
)

func runeLen(value string) int {
	return utf8.RuneCountInString(value)
}

type createSandboxRequest struct {
	Name       *string `json:"name"`
	URL        *string `json:"url"`
	Width      *int    `json:"width"`
	Height     *int    `json:"height"`
	Locale     *string `json:"locale"`
	Timezone   *string `json:"timezone"`
	HTTPProxy  *string `json:"http_proxy"`
	HTTPSProxy *string `json:"https_proxy"`
	NoProxy    *string `json:"no_proxy"`
}

func (req createSandboxRequest) validate() error {
	if req.Name != nil && runeLen(*req.Name) > 63 {
		return errors.New("name must be at most 63 characters")
	}
	if req.URL != nil && runeLen(*req.URL) > 2048 {
		return errors.New("url must be at most 2048 characters")
	}
	if req.Width != nil && (*req.Width < 320 || *req.Width > 3840) {
		return errors.New("width must be between 320 and 3840")
	}
	if req.Height != nil && (*req.Height < 240 || *req.Height > 2160) {
		return errors.New("height must be between 240 and 2160")
	}
	if req.Locale != nil && runeLen(*req.Locale) > 32 {
		return errors.New("locale must be at most 32 characters")
	}
	if req.Timezone != nil && runeLen(*req.Timezone) > 64 {
		return errors.New("timezone must be at most 64 characters")
	}
	if req.HTTPProxy != nil && runeLen(*req.HTTPProxy) > 512 {
		return errors.New("http_proxy must be at most 512 characters")
	}
	if req.HTTPSProxy != nil && runeLen(*req.HTTPSProxy) > 512 {
		return errors.New("https_proxy must be at most 512 characters")
	}
	if req.NoProxy != nil && runeLen(*req.NoProxy) > 1024 {
		return errors.New("no_proxy must be at most 1024 characters")
	}
	return nil
}

func (req createSandboxRequest) options() manager.CreateOptions {
	return manager.CreateOptions{
		Name: req.Name, URL: req.URL, Width: req.Width, Height: req.Height,
		Locale: req.Locale, Timezone: req.Timezone, HTTPProxy: req.HTTPProxy,
		HTTPSProxy: req.HTTPSProxy, NoProxy: req.NoProxy,
	}
}

type updateSandboxRequest struct {
	Name       *string `json:"name"`
	URL        *string `json:"url"`
	Locale     *string `json:"locale"`
	Timezone   *string `json:"timezone"`
	HTTPProxy  *string `json:"http_proxy"`
	HTTPSProxy *string `json:"https_proxy"`
	NoProxy    *string `json:"no_proxy"`
}

func (req updateSandboxRequest) validate() error {
	if req.Name != nil && runeLen(*req.Name) > 63 {
		return errors.New("name must be at most 63 characters")
	}
	if req.URL != nil && runeLen(*req.URL) > 2048 {
		return errors.New("url must be at most 2048 characters")
	}
	if req.Locale != nil && runeLen(*req.Locale) > 32 {
		return errors.New("locale must be at most 32 characters")
	}
	if req.Timezone != nil && runeLen(*req.Timezone) > 64 {
		return errors.New("timezone must be at most 64 characters")
	}
	if req.HTTPProxy != nil && runeLen(*req.HTTPProxy) > 512 {
		return errors.New("http_proxy must be at most 512 characters")
	}
	if req.HTTPSProxy != nil && runeLen(*req.HTTPSProxy) > 512 {
		return errors.New("https_proxy must be at most 512 characters")
	}
	if req.NoProxy != nil && runeLen(*req.NoProxy) > 1024 {
		return errors.New("no_proxy must be at most 1024 characters")
	}
	return nil
}

func (req updateSandboxRequest) options() manager.UpdateOptions {
	return manager.UpdateOptions{
		Name: req.Name, URL: req.URL, Locale: req.Locale, Timezone: req.Timezone,
		HTTPProxy: req.HTTPProxy, HTTPSProxy: req.HTTPSProxy, NoProxy: req.NoProxy,
	}
}

type navigateRequest struct {
	URL string `json:"url"`
}

func (req navigateRequest) validate() error {
	if runeLen(req.URL) < 1 || runeLen(req.URL) > 4096 {
		return errors.New("url must be between 1 and 4096 characters")
	}
	return nil
}

type actionsRequest struct {
	Actions         []cdp.Action `json:"actions"`
	ContinueOnError bool         `json:"continue_on_error"`
}

func (req actionsRequest) validate() error {
	if len(req.Actions) < 1 || len(req.Actions) > 200 {
		return errors.New("actions must contain between 1 and 200 items")
	}
	for index, action := range req.Actions {
		if runeLen(action.Type) < 1 || runeLen(action.Type) > 32 {
			return fmt.Errorf("actions.%d.type must be between 1 and 32 characters", index)
		}
		if action.URL != nil && runeLen(*action.URL) > 4096 {
			return fmt.Errorf("actions.%d.url is too long", index)
		}
		if action.Text != nil && runeLen(*action.Text) > 100000 {
			return fmt.Errorf("actions.%d.text is too long", index)
		}
		if action.Key != nil && runeLen(*action.Key) > 64 {
			return fmt.Errorf("actions.%d.key is too long", index)
		}
		if action.Button != nil && runeLen(*action.Button) > 16 {
			return fmt.Errorf("actions.%d.button is too long", index)
		}
		if action.MS != nil && (*action.MS < 0 || *action.MS > 120000) {
			return fmt.Errorf("actions.%d.ms must be between 0 and 120000", index)
		}
	}
	return nil
}

type commandRequest struct {
	Method string                 `json:"method"`
	Params map[string]interface{} `json:"params"`
}

func (req commandRequest) validate() error {
	if runeLen(req.Method) < 1 || runeLen(req.Method) > 128 {
		return errors.New("method must be between 1 and 128 characters")
	}
	return nil
}

type cdpTicketRequest struct {
	TTLSec *int `json:"ttl_sec"`
}

func (req cdpTicketRequest) validate() error {
	if req.TTLSec != nil && (*req.TTLSec < 30 || *req.TTLSec > 31536000) {
		return errors.New("ttl_sec must be between 30 and 31536000")
	}
	return nil
}

type sessionTicketRequest struct {
	TTLSec *int `json:"ttl_sec"`
}

func (req sessionTicketRequest) validate() error {
	if req.TTLSec != nil && (*req.TTLSec < 30 || *req.TTLSec > 3600) {
		return errors.New("ttl_sec must be between 30 and 3600")
	}
	return nil
}

func decodeJSON(r *http.Request, dst interface{}, disallowUnknown bool) error {
	if r.Body == nil {
		return errors.New("request body is required")
	}
	decoder := json.NewDecoder(r.Body)
	if disallowUnknown {
		decoder.DisallowUnknownFields()
	}
	if err := decoder.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return errors.New("request body is required")
		}
		return err
	}
	return nil
}

func decodeOptionalJSON(r *http.Request, dst interface{}) error {
	if r.Body == nil || r.ContentLength == 0 {
		return nil
	}
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	return nil
}
