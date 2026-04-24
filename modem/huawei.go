package modem

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type sesTokInfo struct {
	XMLName   xml.Name `xml:"response"`
	SessionID string   `xml:"SesInfo"`
	TokInfo   string   `xml:"TokInfo"`
}

var httpClient = &http.Client{Timeout: 10 * time.Second}

func fetchTokens(gatewayIP string) (sessionID, token string, err error) {
	url := fmt.Sprintf("http://%s/api/webserver/SesTokInfo", gatewayIP)
	resp, err := httpClient.Get(url)
	if err != nil {
		return "", "", fmt.Errorf("token request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", "", fmt.Errorf("reading token response: %w", err)
	}

	var info sesTokInfo
	if err := xml.Unmarshal(body, &info); err != nil {
		return "", "", fmt.Errorf("parsing token XML: %w", err)
	}
	if info.TokInfo == "" {
		return "", "", fmt.Errorf("empty token in Huawei response")
	}

	return strings.TrimPrefix(info.SessionID, "SessionID="), info.TokInfo, nil
}

type monitoringStatus struct {
	XMLName          xml.Name `xml:"response"`
	ConnectionStatus int      `xml:"ConnectionStatus"`
}

// checkLTEConnected returns true when the modem reports ConnectionStatus 901 (connected).
// 901 = connected, 902 = disconnected on Huawei HiLink devices.
// The endpoint requires a valid session token.
func checkLTEConnected(gatewayIP string) (bool, error) {
	sessionID, token, err := fetchTokens(gatewayIP)
	if err != nil {
		return false, err
	}

	url := fmt.Sprintf("http://%s/api/monitoring/status", gatewayIP)
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Cookie", "SessionID="+sessionID)
	req.Header.Set("__RequestVerificationToken", token)

	resp, err := httpClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return false, err
	}
	var status monitoringStatus
	if err := xml.Unmarshal(body, &status); err != nil {
		return false, err
	}
	return status.ConnectionStatus == 901, nil
}

func sendRebootCommand(gatewayIP, sessionID, token string) error {
	url := fmt.Sprintf("http://%s/api/device/control", gatewayIP)
	payload := `<?xml version="1.0" encoding="UTF-8"?><request><Control>1</Control></request>`

	req, err := http.NewRequest("POST", url, bytes.NewBufferString(payload))
	if err != nil {
		return fmt.Errorf("creating reboot request: %w", err)
	}
	req.Header.Set("Cookie", "SessionID="+sessionID)
	req.Header.Set("__RequestVerificationToken", token)
	req.Header.Set("Content-Type", "text/xml")

	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("reboot command: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("modem rejected reboot: HTTP %d", resp.StatusCode)
	}
	return nil
}
