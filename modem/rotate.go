package modem

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Rotate reboots the modem via Huawei API, waits for it to come back online,
// then rebuilds its routing tables and updates 3proxy.
//
// If rotation fails, the modem is marked OFFLINE and intentionally kept in
// HAProxy maintenance mode (when other backends are online) so traffic is not
// routed to a dead modem until recovery succeeds.
func (m *Modem) Rotate(ctx context.Context, pool *Pool) error {
	m.mu.Lock()
	if m.status == StatusRotating {
		m.mu.Unlock()
		return nil
	}
	m.status = StatusRotating
	m.mu.Unlock()

	// Only set HAProxy maintenance if other backends are online to absorb traffic.
	// During startup all modems rotate simultaneously — setting all to maint would
	// leave HAProxy with zero backends and cause every request to fail.
	var inMaintenance bool
	for _, other := range pool.All() {
		if other.ID != m.ID && other.GetStatus() == StatusOnline {
			if err := pool.deps.HAProxy.SetMaintenance(m.ID, true); err != nil {
				slog.Warn("HAProxy maintenance set failed, continuing", "modem", m.ID, "error", err)
			} else {
				inMaintenance = true
			}
			break
		}
	}

	var rotErr error
	defer func() {
		m.mu.Lock()
		if rotErr == nil {
			m.status = StatusOnline
			m.lastRotatedAt = time.Now()
			m.lastError = ""
		} else {
			m.status = StatusOffline
			m.lastError = rotErr.Error()
		}
		m.mu.Unlock()

		if rotErr == nil && inMaintenance {
			if err := pool.deps.HAProxy.SetMaintenance(m.ID, false); err != nil {
				slog.Warn("HAProxy ready set failed after rotation", "modem", m.ID, "error", err)
			}
		} else if rotErr != nil && inMaintenance {
			slog.Warn("keeping failed modem in HAProxy maintenance mode", "modem", m.ID, "error", rotErr)
		}
	}()

	sessionID, token, err := pool.deps.Huawei.FetchTokens(ctx, m.GatewayIP)
	if err != nil {
		rotErr = fmt.Errorf("token fetch failed: %w", err)
		slog.Error("modem rotation failed", "modem", m.ID, "stage", "fetch_tokens", "error", err)
		return rotErr
	}

	if err := pool.deps.Huawei.SendRebootCommand(ctx, m.GatewayIP, sessionID, token); err != nil {
		rotErr = fmt.Errorf("reboot command failed: %w", err)
		slog.Error("modem rotation failed", "modem", m.ID, "stage", "reboot", "error", err)
		return rotErr
	}

	if err := m.waitForBoot(ctx, pool); err != nil {
		rotErr = fmt.Errorf("boot wait failed: %w", err)
		slog.Error("modem rotation failed", "modem", m.ID, "stage", "boot_wait", "error", err)
		return rotErr
	}

	if err := m.waitForLTE(ctx, pool); err != nil {
		rotErr = fmt.Errorf("LTE connect wait failed: %w", err)
		slog.Error("modem rotation failed", "modem", m.ID, "stage", "lte_wait", "error", err)
		return rotErr
	}

	localIP, err := pool.deps.Network.RecoverInterface(ctx, m.GatewayIP, m.TableName)
	if err != nil {
		rotErr = fmt.Errorf("network recovery failed: %w", err)
		slog.Error("modem rotation failed", "modem", m.ID, "stage", "network_recover", "error", err)
		return rotErr
	}
	m.SetLocalIP(localIP)

	if err := pool.Regenerate3Proxy(ctx); err != nil {
		rotErr = fmt.Errorf("3proxy update failed: %w", err)
		slog.Error("modem rotation failed", "modem", m.ID, "stage", "3proxy", "error", err)
		return rotErr
	}

	slog.Info("modem rotation complete", "modem", m.ID, "local_ip", localIP)
	return nil
}

// Recover skips the modem reboot and jumps straight to network recovery.
// Used for hot-plug events or when a modem is stuck in a zombie state.
func (m *Modem) Recover(ctx context.Context, pool *Pool) error {
	slog.Info("running network recovery (no reboot)", "modem", m.ID)

	localIP, err := pool.deps.Network.RecoverInterface(ctx, m.GatewayIP, m.TableName)
	if err != nil {
		m.mu.Lock()
		m.status = StatusOffline
		m.lastError = err.Error()
		m.mu.Unlock()
		return err
	}
	m.SetLocalIP(localIP)

	if err := pool.Regenerate3Proxy(ctx); err != nil {
		m.mu.Lock()
		m.status = StatusOffline
		m.lastError = err.Error()
		m.mu.Unlock()
		return err
	}

	if err := pool.deps.HAProxy.SetMaintenance(m.ID, false); err != nil {
		slog.Warn("HAProxy ready set failed during recovery (continuing)", "modem", m.ID, "error", err)
	}

	m.mu.Lock()
	m.status = StatusOnline
	m.lastError = ""
	m.mu.Unlock()

	slog.Info("modem recovery complete", "modem", m.ID, "local_ip", localIP)
	return nil
}

func (m *Modem) waitForBoot(ctx context.Context, pool *Pool) error {
	powerDown := pool.deps.Timings.powerDownWait()
	slog.Info("waiting for modem hardware power down", "modem", m.ID, "duration", powerDown)
	if err := sleepCtx(ctx, powerDown); err != nil {
		return err
	}

	slog.Info("polling modem web server", "modem", m.ID)
	bootTimeout := pool.deps.Timings.bootTimeout()
	pollInterval := pool.deps.Timings.pollInterval()
	deadline := time.Now().Add(bootTimeout)

	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return err
		}
		_ = pool.deps.Network.WakeMissingInterfaces(ctx)

		up, err := pool.deps.Huawei.CheckWebUp(ctx, m.GatewayIP)
		if err == nil && up {
			slog.Info("modem web server up", "modem", m.ID)
			return nil
		}
		if err := sleepCtx(ctx, pollInterval); err != nil {
			return err
		}
	}

	return fmt.Errorf("modem did not come back within %v", bootTimeout)
}

// waitForLTE polls the Huawei monitoring API until the modem reports LTE connected (status 901).
func (m *Modem) waitForLTE(ctx context.Context, pool *Pool) error {
	slog.Info("waiting for LTE connection", "modem", m.ID)
	lteTimeout := pool.deps.Timings.lteTimeout()
	pollInterval := pool.deps.Timings.pollInterval()
	deadline := time.Now().Add(lteTimeout)

	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return err
		}
		connected, err := pool.deps.Huawei.CheckLTEConnected(ctx, m.GatewayIP)
		if err == nil && connected {
			slog.Info("modem LTE connected", "modem", m.ID)
			return nil
		}
		if err := sleepCtx(ctx, pollInterval); err != nil {
			return err
		}
	}
	return fmt.Errorf("modem did not connect to LTE within %v", lteTimeout)
}
