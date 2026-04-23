package main

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/joho/godotenv"
)

// --- 1. CONFIGURATION & STRUCTS ---

type SesTokInfo struct {
	XMLName   xml.Name `xml:"response"`
	SessionID string   `xml:"SesInfo"`
	TokInfo   string   `xml:"TokInfo"`
}

type Modem struct {
	ID        string `json:"id"`
	GatewayIP string `json:"gateway_ip"`
	TableName string `json:"table_name"`
	LocalPort int    `json:"local_port"`
	Status    string `json:"-"` // Ignore in JSON parsing
	mu        sync.Mutex
}

var proxyPool []*Modem
var httpClient = &http.Client{Timeout: 10 * time.Second}

// --- 2. THE MAIN ENGINE ---

func main() {
	log.Println("Starting Smart Rotator Daemon...")

	// 1. Load the .env file
	if err := godotenv.Load(); err != nil {
		log.Println("Warning: No .env file found. Falling back to default system variables.")
	}

	apiPort := os.Getenv("API_PORT")
	if apiPort == "" {
		apiPort = "5000"
	}

	// 2. Load the hardware configuration
	loadConfiguration("config.json")

	// --- NEW: PRE-FLIGHT NETWORK WAKEUP ---
	log.Println("Waking up all USB network interfaces...")
	wakeupCmd := exec.Command("bash", "-c", `
		for iface in $(ip -o link show | awk -F': ' '{print $2}' | grep -E "^eth[1-9]"); do
			ip link set dev "$iface" up 2>/dev/null
			dhclient -v "$iface" 2>/dev/null
		done
	`)
	wakeupCmd.Run()

	log.Println("Waiting 5 seconds for local IPs to be assigned before sending commands...")
	time.Sleep(5 * time.Second)

	// --- BOOTSTRAP: STAGGERED HARDWARE RESET ---
	log.Println("Bootstrapping network: Triggering staggered hardware reboots...")
	for i, m := range proxyPool {
		// Pass the index 'i' into the goroutine so we can multiply the delay
		go func(modem *Modem, index int) {

			// Stagger each modem's boot by 15 seconds (0s, 15s, 30s)
			delay := time.Duration(index*15) * time.Second
			if delay > 0 {
				log.Printf("[%s] Waiting %v to prevent USB power spikes...", modem.ID, delay)
				time.Sleep(delay)
			}

			log.Printf("[%s] Sending startup reboot command...", modem.ID)
			modem.Rotate()

		}(m, i)
	}
	// -----------------------------------------

	// 3. Setup REST API
	http.HandleFunc("/api/rotate", handleManualRotate)
	http.HandleFunc("/api/status", handleStatus)
	http.HandleFunc("/api/recover", handleManualRecover)

	log.Printf("API Server listening on :%s", apiPort)
	if err := http.ListenAndServe(":"+apiPort, nil); err != nil {
		log.Fatalf("Server crashed: %v", err)
	}
}

func loadConfiguration(filename string) {
	file, err := os.Open(filename)
	if err != nil {
		log.Fatalf("Failed to open %s: %v", filename, err)
	}
	defer file.Close()

	bytes, _ := io.ReadAll(file)
	if err := json.Unmarshal(bytes, &proxyPool); err != nil {
		log.Fatalf("Failed to parse config.json: %v", err)
	}

	for _, m := range proxyPool {
		m.Status = "ONLINE"
	}
	log.Printf("Successfully loaded %d modems from config.", len(proxyPool))
}

// --- 3. THE ROTATION LOGIC ---

func (m *Modem) Rotate() {
	m.mu.Lock()
	if m.Status == "ROTATING" {
		m.mu.Unlock()
		return
	}
	m.Status = "ROTATING"
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		m.Status = "ONLINE"
		m.mu.Unlock()
	}()

	log.Printf("[%s] Starting rotation sequence...", m.ID)

	sessionID, token, err := fetchTokens(m.GatewayIP)
	if err != nil {
		log.Printf("[%s] ERROR fetching tokens: %v", m.ID, err)
		return
	}

	err = sendRebootCommand(m.GatewayIP, sessionID, token)
	if err != nil {
		log.Printf("[%s] ERROR sending reboot command: %v", m.ID, err)
		return
	}

	// Step 3: Smart Hardware Polling
	err = m.waitForBoot()
	if err != nil {
		log.Printf("[%s] BOOT FAILED: %v", m.ID, err)
		return
	}

	log.Printf("[%s] Executing surgical network recovery...", m.ID)
	err = m.recoverNetwork()
	if err != nil {
		log.Printf("[%s] RECOVERY FAILED: %v", m.ID, err)
		return
	}

	log.Printf("[%s] Rotation completely successfully!", m.ID)
}

// --- 4. HARDWARE API COMMUNICATION ---

func fetchTokens(gateway string) (string, string, error) {
	url := fmt.Sprintf("http://%s/api/webserver/SesTokInfo", gateway)
	req, _ := http.NewRequest("GET", url, nil)

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	var tokInfo SesTokInfo
	xml.Unmarshal(body, &tokInfo)

	cleanSession := strings.Replace(tokInfo.SessionID, "SessionID=", "", 1)
	return cleanSession, tokInfo.TokInfo, nil
}

func sendRebootCommand(gateway, session, token string) error {
	url := fmt.Sprintf("http://%s/api/device/control", gateway)
	xmlPayload := `<?xml version="1.0" encoding="UTF-8"?><request><Control>1</Control></request>`

	req, _ := http.NewRequest("POST", url, bytes.NewBuffer([]byte(xmlPayload)))
	req.Header.Set("Cookie", "SessionID="+session)
	req.Header.Set("__RequestVerificationToken", token)
	req.Header.Set("Content-Type", "text/xml")

	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("modem rejected reboot command")
	}
	return nil
}

// --- 5. THE SURGICAL LINUX RECOVERY ---

func (m *Modem) recoverNetwork() error {
	subnet := strings.TrimSuffix(m.GatewayIP, "1") // e.g., "192.168.69."

	recoveryScript := fmt.Sprintf(`
		# 1. Wake up interfaces
		for iface in $(ip -o link show | awk -F': ' '{print $2}' | grep -E "^eth[1-9]"); do
			ip link set dev "$iface" up 2>/dev/null
			dhclient -v "$iface" 2>/dev/null
		done

		# 2. Find the new IP and Interface dynamically
		MODEM_LOCAL_IP=""
		IFACE=""
		for i in {1..5}; do
			MODEM_LOCAL_IP=$(ip -4 -o addr show | grep "%s" | awk '{print $4}' | cut -d/ -f1 | head -n 1)
			IFACE=$(ip -4 -o addr show | grep "%s" | awk '{print $2}' | head -n 1)
			if [ -n "$MODEM_LOCAL_IP" ] && [ -n "$IFACE" ]; then break; fi
			sleep 2
		done

		if [ -z "$MODEM_LOCAL_IP" ]; then exit 1; fi

		# 3. Restore Routing Tables
		ip route add default via %s dev $IFACE table %s 2>/dev/null
		ip rule add from $MODEM_LOCAL_IP table %s 2>/dev/null

		# 4. Inject into 3proxy and restart
		sed -i "s/proxy -n -p%d -i127.0.0.1 -e.*/proxy -n -p%d -i127.0.0.1 -e$MODEM_LOCAL_IP/" /etc/3proxy/3proxy.cfg
		systemctl restart 3proxy
	`,
		subnet, subnet,
		m.GatewayIP, m.TableName, m.TableName,
		m.LocalPort, m.LocalPort)

	cmd := exec.Command("bash", "-c", recoveryScript)

	// Capture standard error for debugging if the bash script fails
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err != nil {
		return fmt.Errorf("bash failed: %v, stderr: %s", err, stderr.String())
	}
	return nil
}

// --- 6. REST API HANDLERS ---

func handleManualRotate(w http.ResponseWriter, r *http.Request) {
	expectedKey := os.Getenv("API_SECRET_KEY")
	providedKey := r.Header.Get("Authorization")

	if expectedKey != "" && providedKey != "Bearer "+expectedKey {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	modemID := r.URL.Query().Get("id")
	for _, m := range proxyPool {
		if m.ID == modemID {
			go m.Rotate()
			w.WriteHeader(http.StatusAccepted)
			w.Write([]byte(fmt.Sprintf("Rotation triggered in background for %s", modemID)))
			return
		}
	}
	http.Error(w, "Modem not found", http.StatusNotFound)
}

func handleStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	var states []map[string]interface{}
	for _, m := range proxyPool {
		m.mu.Lock()
		states = append(states, map[string]interface{}{
			"id":         m.ID,
			"gateway_ip": m.GatewayIP,
			"status":     m.Status,
		})
		m.mu.Unlock()
	}
	json.NewEncoder(w).Encode(states)
}

func handleManualRecover(w http.ResponseWriter, r *http.Request) {
	// Security check
	expectedKey := os.Getenv("API_SECRET_KEY")
	providedKey := r.Header.Get("Authorization")

	if expectedKey != "" && providedKey != "Bearer "+expectedKey {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	modemID := r.URL.Query().Get("id")
	for _, m := range proxyPool {
		if m.ID == modemID {
			// Run the network recovery asynchronously
			go func(modem *Modem) {
				log.Printf("[%s] Manual jumpstart triggered...", modem.ID)
				err := modem.recoverNetwork()
				if err != nil {
					log.Printf("[%s] Jumpstart failed: %v", modem.ID, err)
				} else {
					log.Printf("[%s] Jumpstart complete! Back online.", modem.ID)
				}
			}(m)

			w.WriteHeader(http.StatusAccepted)
			w.Write([]byte(fmt.Sprintf("Hardware jumpstart triggered for %s", modemID)))
			return
		}
	}
	http.Error(w, "Modem not found", http.StatusNotFound)
}

// --- NEW: SMART POLLING FUNCTION ---
func (m *Modem) waitForBoot() error {
	log.Printf("[%s] Waiting 15s for hardware to physically power down...", m.ID)
	time.Sleep(15 * time.Second) // Baseline physical power-cycle

	log.Printf("[%s] Polling hardware for network readiness...", m.ID)
	timeout := time.Now().Add(60 * time.Second) // Give up after 60 seconds of polling

	for time.Now().Before(timeout) {
		// 1. Aggressively wake up the USB interfaces so we have a communication path
		exec.Command("bash", "-c", `
			for iface in $(ip -o link show | awk -F': ' '{print $2}' | grep -E "^eth[1-9]"); do
				ip link set dev "$iface" up 2>/dev/null
				dhclient -v "$iface" 2>/dev/null
			done
		`).Run()

		// 2. Try to knock on the Huawei web server's door
		resp, err := httpClient.Get(fmt.Sprintf("http://%s/", m.GatewayIP))

		// 3. If it answers with "200 OK", the internal OS is fully booted!
		if err == nil && resp.StatusCode == http.StatusOK {
			resp.Body.Close()
			log.Printf("[%s] Web server is UP! Waiting 5s for Banglalink LTE radio to lock...", m.ID)
			time.Sleep(5 * time.Second)
			return nil
		}

		// If it failed, wait 3 seconds and ask again
		time.Sleep(3 * time.Second)
	}

	return fmt.Errorf("modem timed out and failed to come back online")
}
