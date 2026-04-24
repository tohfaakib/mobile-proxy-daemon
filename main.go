package main

import (
	"log"
	"net/http"
	"os"
	"os/exec"
	"time"

	"github.com/joho/godotenv"

	"proxy-rotator/api"
	"proxy-rotator/config"
	"proxy-rotator/modem"
	"proxy-rotator/scheduler"
)

func main() {
	log.Println("Starting Smart Proxy Rotator...")

	if err := godotenv.Load(); err != nil {
		log.Println("No .env file — using system environment.")
	}

	apiPort := os.Getenv("API_PORT")
	if apiPort == "" {
		apiPort = "5000"
	}

	cfg, err := config.Load("config.json")
	if err != nil {
		log.Fatalf("Failed to load config.json: %v", err)
	}

	pool := modem.NewPool()
	for _, mc := range cfg.Modems {
		pool.Add(modem.New(mc.ID, mc.GatewayIP, mc.TableName, mc.LocalPort))
	}
	log.Printf("Loaded %d modem(s).", pool.Count())

	// Pre-flight: bring up all USB ethernet interfaces before sending any commands.
	log.Println("Pre-flight: waking USB interfaces...")
	wakeAllInterfaces()
	log.Println("Waiting 5s for IP assignment...")
	time.Sleep(5 * time.Second)

	// Staggered startup rotation — 15s apart to stay within USB power budget.
	// Always rotate on startup: the Huawei reboot command is what triggers
	// the modem to connect to LTE. Without it modems stay in blinking state.
	for i, m := range pool.All() {
		go func(m *modem.Modem, delay time.Duration) {
			if delay > 0 {
				log.Printf("[%s] Boot delay: %v", m.ID, delay)
				time.Sleep(delay)
			}
			m.Rotate(pool)
		}(m, time.Duration(i)*15*time.Second)
	}

	// Escalator-style scheduler: only rotates modems that have active traffic.
	sched := scheduler.New(pool, cfg.IdleTimeout())
	go sched.Run()

	srv := api.NewServer(pool, cfg, "config.json")
	log.Printf("API listening on :%s", apiPort)
	if err := http.ListenAndServe(":"+apiPort, srv); err != nil {
		log.Fatalf("Server error: %v", err)
	}
}

func wakeAllInterfaces() {
	script := `
		for iface in $(ip -o link show | awk -F': ' '{print $2}' | grep -E "^eth[1-9]"); do
			ip link set dev "$iface" up 2>/dev/null
			dhclient -1 -v "$iface" 2>/dev/null
		done
	`
	exec.Command("bash", "-c", script).Run()
}
