package modem

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const maxModemResponseBytes = 1 << 20 // 1 MiB

// HuaweiClient defines the HTTP/XML operations performed against Huawei HiLink modems.
type HuaweiClient interface {
	FetchTokens(ctx context.Context, gatewayIP string) (sessionID, token string, err error)
	SendRebootCommand(ctx context.Context, gatewayIP, sessionID, token string) error
	CheckWebUp(ctx context.Context, gatewayIP string) (bool, error)
	CheckLTEConnected(ctx context.Context, gatewayIP string) (bool, error)
}

// HTTPHuaweiClient is the production Huawei HiLink API client.
type HTTPHuaweiClient struct {
	Client *http.Client
}

// NewHuaweiClient returns an HTTPHuaweiClient with a 10s request timeout.
func NewHuaweiClient() *HTTPHuaweiClient {
	return &HTTPHuaweiClient{
		Client: &http.Client{Timeout: 10 * time.Second},
	}
}

var defaultHuaweiHTTPClient = &http.Client{Timeout: 10 * time.Second}

func (h *HTTPHuaweiClient) httpClient() *http.Client {
	if h != nil && h.Client != nil {
		return h.Client
	}
	return defaultHuaweiHTTPClient
}

type sesTokInfo struct {
	XMLName   xml.Name `xml:"response"`
	SessionID string   `xml:"SesInfo"`
	TokInfo   string   `xml:"TokInfo"`
}

type monitoringStatus struct {
	XMLName          xml.Name `xml:"response"`
	ConnectionStatus int      `xml:"ConnectionStatus"`
}

type huaweiError struct {
	XMLName xml.Name `xml:"error"`
	Code    string   `xml:"code"`
	Message string   `xml:"message"`
}

func parseHuaweiError(body []byte) error {
	var he huaweiError
	if err := xml.Unmarshal(body, &he); err == nil && he.XMLName.Local == "error" && he.Code != "" {
		if he.Message != "" {
			return fmt.Errorf("huawei API error code %s (%s)", he.Code, he.Message)
		}
		return fmt.Errorf("huawei API error code %s", he.Code)
	}
	return nil
}

func readLimitedBody(r io.Reader) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r, maxModemResponseBytes))
}

func (h *HTTPHuaweiClient) FetchTokens(ctx context.Context, gatewayIP string) (sessionID, token string, err error) {
	url := fmt.Sprintf("http://%s/api/webserver/SesTokInfo", gatewayIP)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", "", fmt.Errorf("creating token request: %w", err)
	}
	resp, err := h.httpClient().Do(req)
	if err != nil {
		return "", "", fmt.Errorf("token request: %w", err)
	}
	defer resp.Body.Close()

	body, err := readLimitedBody(resp.Body)
	if err != nil {
		return "", "", fmt.Errorf("reading token response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("token request returned HTTP %d", resp.StatusCode)
	}
	if apiErr := parseHuaweiError(body); apiErr != nil {
		return "", "", apiErr
	}

	var info sesTokInfo
	if err := xml.Unmarshal(body, &info); err != nil {
		return "", "", fmt.Errorf("parsing token XML: %w", err)
	}
	if strings.TrimSpace(info.TokInfo) == "" {
		return "", "", fmt.Errorf("empty token in Huawei response")
	}

	return strings.TrimPrefix(strings.TrimSpace(info.SessionID), "SessionID="), strings.TrimSpace(info.TokInfo), nil
}

// CheckWebUp returns true when the modem web server responds with HTTP 200.
func (h *HTTPHuaweiClient) CheckWebUp(ctx context.Context, gatewayIP string) (bool, error) {
	url := fmt.Sprintf("http://%s/", gatewayIP)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false, err
	}
	resp, err := h.httpClient().Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return resp.StatusCode == http.StatusOK, nil
}

// CheckLTEConnected returns true when the modem reports ConnectionStatus 901 (connected).
// 901 = connected, 902 = disconnected on Huawei HiLink devices.
func (h *HTTPHuaweiClient) CheckLTEConnected(ctx context.Context, gatewayIP string) (bool, error) {
	sessionID, token, err := h.FetchTokens(ctx, gatewayIP)
	if err != nil {
		return false, err
	}

	url := fmt.Sprintf("http://%s/api/monitoring/status", gatewayIP)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Cookie", "SessionID="+sessionID)
	req.Header.Set("__RequestVerificationToken", token)

	resp, err := h.httpClient().Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	body, err := readLimitedBody(resp.Body)
	if err != nil {
		return false, err
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("monitoring status returned HTTP %d", resp.StatusCode)
	}
	if apiErr := parseHuaweiError(body); apiErr != nil {
		return false, apiErr
	}

	var status monitoringStatus
	if err := xml.Unmarshal(body, &status); err != nil {
		return false, err
	}
	return status.ConnectionStatus == 901, nil
}

func (h *HTTPHuaweiClient) SendRebootCommand(ctx context.Context, gatewayIP, sessionID, token string) error {
	url := fmt.Sprintf("http://%s/api/device/control", gatewayIP)
	payload := `<?xml version="1.0" encoding="UTF-8"?><request><Control>1</Control></request>`

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewBufferString(payload))
	if err != nil {
		return fmt.Errorf("creating reboot request: %w", err)
	}
	req.Header.Set("Cookie", "SessionID="+sessionID)
	req.Header.Set("__RequestVerificationToken", token)
	req.Header.Set("Content-Type", "text/xml")

	resp, err := h.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("reboot command: %w", err)
	}
	defer resp.Body.Close()

	body, err := readLimitedBody(resp.Body)
	if err != nil {
		return fmt.Errorf("reading reboot response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("modem rejected reboot: HTTP %d", resp.StatusCode)
	}
	if apiErr := parseHuaweiError(body); apiErr != nil {
		return fmt.Errorf("modem rejected reboot: %w", apiErr)
	}
	return nil
}
