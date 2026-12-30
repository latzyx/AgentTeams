// Package wecom implements login and read-only directory access for a single
// enterprise's self-built application. Credentials never leave the Controller.
package wecom

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const api = "https://qyapi.weixin.qq.com/cgi-bin/"

type Client struct {
	corpID, agentID, secret string
	http                    *http.Client
	mu                      sync.Mutex
	token                   string
	expires                 time.Time
}

func New(corpID, agentID, secret string) (*Client, error) {
	if !regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`).MatchString(corpID) || strings.TrimSpace(secret) == "" {
		return nil, errors.New("WeCom requires a CorpID and application Secret")
	}
	n, err := strconv.ParseUint(agentID, 10, 64)
	if err != nil || n == 0 {
		return nil, errors.New("invalid WeCom AgentID")
	}
	return &Client{corpID: corpID, agentID: agentID, secret: secret,
		http: &http.Client{Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

func (c *Client) Issuer() string { return "https://work.weixin.qq.com/" + c.corpID }

func (c *Client) LoginURL(redirect, state string, inApp bool) string {
	q := url.Values{"appid": {c.corpID}, "agentid": {c.agentID}, "redirect_uri": {redirect}, "state": {state}}
	if inApp {
		q.Set("response_type", "code")
		q.Set("scope", "snsapi_base")
		return "https://open.weixin.qq.com/connect/oauth2/authorize?" + q.Encode() + "#wechat_redirect"
	}
	q.Set("login_type", "CorpApp")
	return "https://login.work.weixin.qq.com/wwlogin/sso/login?" + q.Encode()
}

type apiError int

func (e apiError) Error() string { return fmt.Sprintf("WeCom API error %d", int(e)) }

// A transport error or an upstream error message may contain a request URL,
// including the app secret, access_token or code. Only report a numeric code.
func (c *Client) get(ctx context.Context, path string, q url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, api+path+"?"+q.Encode(), nil)
	if err != nil {
		return errors.New("invalid WeCom request")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return errors.New("WeCom connection failed or timed out")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("WeCom HTTP %d", resp.StatusCode)
	}
	const limit = 16 << 20
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	var status struct {
		Code *int `json:"errcode"`
	}
	if err != nil || len(b) > limit || json.Unmarshal(b, &status) != nil || status.Code == nil {
		return errors.New("invalid WeCom response")
	}
	if *status.Code != 0 {
		return apiError(*status.Code)
	}
	if json.Unmarshal(b, out) != nil {
		return errors.New("malformed WeCom data")
	}
	return nil
}

func (c *Client) accessToken(ctx context.Context, rejected string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && c.token != rejected && time.Now().Before(c.expires) {
		return c.token, nil
	}
	var response struct {
		Token   string `json:"access_token"`
		Expires int    `json:"expires_in"`
	}
	err := c.get(ctx, "gettoken", url.Values{"corpid": {c.corpID}, "corpsecret": {c.secret}}, &response)
	if err != nil {
		return "", err
	}
	if response.Token == "" || response.Expires <= 0 {
		return "", errors.New("WeCom did not issue an app token")
	}
	c.token = response.Token
	c.expires = time.Now().Add(time.Duration(min(7200, response.Expires)-60) * time.Second)
	return c.token, nil
}

func (c *Client) call(ctx context.Context, path string, q url.Values, out any) error {
	t, err := c.accessToken(ctx, "")
	if err != nil {
		return err
	}
	q.Set("access_token", t)
	err = c.get(ctx, path, q, out)
	if err != apiError(42001) && err != apiError(40014) {
		return err
	}
	// A rejected app token did not consume the operation. Refresh only once.
	t, err = c.accessToken(ctx, t)
	if err != nil {
		return err
	}
	q.Set("access_token", t)
	return c.get(ctx, path, q, out)
}

// Authenticate excludes external contacts, disabled accounts and people whose
// current primary department cannot be verified within the app's visibility.
func (c *Client) Authenticate(ctx context.Context, code string) (Member, error) {
	var identity struct {
		UserID string `json:"userid"`
	}
	if err := c.call(ctx, "auth/getuserinfo", url.Values{"code": {code}}, &identity); err != nil {
		return Member{}, err
	}
	if identity.UserID == "" {
		return Member{}, errors.New("an internal WeCom user is required")
	}
	var profile user
	if err := c.call(ctx, "user/get", url.Values{"userid": {identity.UserID}}, &profile); err != nil {
		return Member{}, err
	}
	m, err := profile.member()
	if err != nil || !m.Active || !strings.EqualFold(m.UserID, identity.UserID) {
		return Member{}, errors.New("WeCom account is inactive or has no verified primary department")
	}
	return m, nil
}
