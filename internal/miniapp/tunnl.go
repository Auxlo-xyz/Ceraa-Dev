package miniapp

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"ceraa/internal/envs"
)

const (
	tunnlHost    = "proxy.tunnl.gg"
	tunnlSuffix  = ".tunnl.gg"
	tunnlStartup = 45 * time.Second
)

// tunnelBackend keeps cloudflared as the default. tunnl.gg is opt-in because it
// needs ssh and an outbound HTTP CONNECT proxy.
func tunnelBackend() string {
	switch strings.ToLower(strings.TrimSpace(envs.Get("MINIAPP_TUNNEL"))) {
	case "tunnl", "tunnl.gg":
		return "tunnl"
	case "localhost.run", "localhostrun", "localhost":
		return "localhost.run"
	default:
		return "cloudflared"
	}
}

func tunnlOriginFrom(line string) string {
	var event struct {
		Event string `json:"event"`
		URL   string `json:"url"`
	}
	if json.Unmarshal([]byte(line), &event) == nil && event.Event == "tunnel" {
		candidate := strings.TrimSpace(event.URL)
		host := hostOf(candidate)
		if strings.HasPrefix(candidate, "https://") && len(host) > len(tunnlSuffix) && strings.EqualFold(host[len(host)-len(tunnlSuffix):], tunnlSuffix) {
			return "https://" + host
		}
	}
	const marker = "https://"
	for _, part := range strings.Split(line, marker)[1:] {
		end := strings.IndexAny(part, " \t\"'`),;|")
		if end == 0 {
			continue
		}
		if end < 0 {
			end = len(part)
		}
		host := hostOf(marker + part[:end])
		if len(host) <= len(tunnlSuffix) || !strings.EqualFold(host[len(host)-len(tunnlSuffix):], tunnlSuffix) {
			continue
		}
		return marker + host
	}
	return ""
}

func localhostRunOriginFrom(line string) string {
	var event struct {
		Data struct {
			Address string `json:"address"`
			Message string `json:"message"`
		} `json:"data"`
	}
	if json.Unmarshal([]byte(line), &event) == nil {
		for _, candidate := range []string{event.Data.Address, event.Data.Message} {
			if origin := localhostRunOriginFromText(candidate); origin != "" {
				return origin
			}
		}
	}
	return localhostRunOriginFromText(line)
}

func localhostRunOriginFromText(text string) string {
	for _, token := range strings.Fields(text) {
		token = strings.Trim(token, "\"'`),;|{}")
		token = strings.TrimPrefix(token, "https://")
		token = strings.TrimPrefix(token, "http://")
		token = strings.TrimSuffix(token, ".")
		if localhostRunHost(token) {
			return "https://" + token
		}
	}
	return ""
}

func localhostRunHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "" || host == "admin.localhost.run" {
		return false
	}
	return strings.HasSuffix(host, ".localhost.run") || strings.HasSuffix(host, ".lhrtunnel.link") || strings.HasSuffix(host, ".lhr.life") || strings.HasSuffix(host, ".lhr.rocks")
}

func startLocalhostRun(base context.Context, address string) (*Tunnel, error) {
	if base == nil {
		base = context.Background()
	}
	local := strings.TrimPrefix(address, "http://")
	if _, _, err := net.SplitHostPort(local); err != nil {
		return nil, fmt.Errorf("invalid Mini App address: %w", err)
	}
	executable, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("find Ceraa executable for localhost.run: %w", err)
	}
	sshName := strings.TrimSpace(envs.Get("MINIAPP_TUNNL_SSH"))
	if sshName == "" {
		sshName = "ssh"
	}
	ssh, err := exec.LookPath(sshName)
	if err != nil {
		return nil, fmt.Errorf("find ssh for localhost.run: %w", err)
	}
	proxyCommand := shellQuote(executable) + " tunnel-relay %h %p"
	args := []string{
		"-n",
		"-T",
		"-o", "ExitOnForwardFailure=yes",
		"-o", "ServerAliveInterval=30",
		"-o", "ServerAliveCountMax=3",
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "ProxyCommand=" + proxyCommand,
		"-R", "80:" + local,
		"nokey@localhost.run",
		"--",
		"--output",
		"json",
	}
	return startTunnelProcess(base, ssh, args, "http://"+local, localhostRunOriginFrom, tunnlStartup)
}

func startTunnl(base context.Context, address string) (*Tunnel, error) {
	if base == nil {
		base = context.Background()
	}
	local := strings.TrimPrefix(address, "http://")
	if _, _, err := net.SplitHostPort(local); err != nil {
		return nil, fmt.Errorf("invalid Mini App address: %w", err)
	}
	executable, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("find Ceraa executable for tunnl.gg: %w", err)
	}
	sshName := strings.TrimSpace(envs.Get("MINIAPP_TUNNL_SSH"))
	if sshName == "" {
		sshName = "ssh"
	}
	ssh, err := exec.LookPath(sshName)
	if err != nil {
		return nil, fmt.Errorf("find ssh for tunnl.gg: %w", err)
	}
	user := "proxy"
	if tunnlStable() {
		user = "stable"
	}
	proxyCommand := shellQuote(executable) + " tunnel-relay %h %p"
	args := []string{
		"-n",
		"-T",
		"-o", "ExitOnForwardFailure=yes",
		"-o", "ServerAliveInterval=30",
		"-o", "ServerAliveCountMax=3",
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "ProxyCommand=" + proxyCommand,
		"-R", "80:" + local,
		user + "@" + tunnlHost,
		"output=json",
	}
	return startTunnelProcess(base, ssh, args, "http://"+local, tunnlOriginFrom, tunnlStartup)
}

func tunnlStable() bool {
	switch strings.ToLower(strings.TrimSpace(envs.Get("MINIAPP_TUNNL_STABLE"))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func startTunnelProcess(base context.Context, command string, args []string, address string, parse func(string) string, startup time.Duration) (*Tunnel, error) {
	if command == "" {
		return nil, errors.New("no tunnel client to run")
	}
	if base == nil {
		base = context.Background()
	}
	reapStaleTunnels(address)
	ctx, cancel := context.WithCancel(base)
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.WaitDelay = tunnelDrain
	sink := &lineSink{}
	found := make(chan string, 1)
	sink.line = func(text string) {
		if origin := parse(text); origin != "" {
			select {
			case found <- origin:
			default:
			}
		}
	}
	cmd.Stdout = sink
	logFile := openTunnelLog()
	if logFile != nil {
		cmd.Stderr = io.MultiWriter(sink, logFile)
	} else {
		cmd.Stderr = sink
	}
	if err := cmd.Start(); err != nil {
		cancel()
		if logFile != nil {
			_ = logFile.Close()
		}
		return nil, fmt.Errorf("start %s: %w", command, err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		if logFile != nil {
			_ = logFile.Close()
		}
		close(done)
	}()
	timer := time.NewTimer(startup)
	defer timer.Stop()
	select {
	case origin := <-found:
		return &Tunnel{origin: origin, cancel: cancel, done: done}, nil
	case <-ctx.Done():
		cancel()
		<-done
		return nil, errors.New("the Mini App surface closed before the tunnel announced an address")
	case <-done:
		cancel()
		reportTunnel(sink)
		return nil, tunnelFailure("the tunnel client exited before announcing an address", sink)
	case <-timer.C:
		cancel()
		<-done
		reportTunnel(sink)
		return nil, tunnelFailure("the tunnel client announced no address in time", sink)
	}
}

// RunTunnelRelay is the hidden child command used by ssh's ProxyCommand. It
// turns the configured HTTP CONNECT proxy into a bidirectional SSH stream.
func RunTunnelRelay(host, port string) error {
	proxy := envs.GetWith("https_proxy", "HTTPS_PROXY", "http_proxy", "HTTP_PROXY")
	if proxy == "" {
		return errors.New("no HTTP proxy configured for tunnl.gg")
	}
	proxyURL, err := url.Parse(proxy)
	if err != nil || proxyURL.Hostname() == "" {
		return errors.New("invalid HTTP proxy configured for tunnl.gg")
	}
	proxyPort := proxyURL.Port()
	if proxyPort == "" {
		proxyPort = "80"
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(proxyURL.Hostname(), proxyPort), 20*time.Second)
	if err != nil {
		return fmt.Errorf("connect to HTTP proxy: %w", err)
	}
	defer conn.Close()
	request := "CONNECT " + net.JoinHostPort(host, port) + " HTTP/1.1\r\nHost: " + net.JoinHostPort(host, port) + "\r\nProxy-Connection: Keep-Alive\r\n"
	if userinfo := proxyURL.User; userinfo != nil {
		basic := userinfo.Username() + ":"
		if password, ok := userinfo.Password(); ok {
			basic += password
		}
		request += "Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(basic)) + "\r\n"
	}
	if _, err := io.WriteString(conn, request+"\r\n"); err != nil {
		return fmt.Errorf("write HTTP CONNECT: %w", err)
	}
	reader := bufio.NewReader(conn)
	response, err := reader.ReadString('\n')
	if err != nil {
		return fmt.Errorf("read HTTP proxy response: %w", err)
	}
	if !strings.Contains(response, " 200 ") {
		return fmt.Errorf("HTTP proxy refused CONNECT: %s", strings.TrimSpace(response))
	}
	for {
		line, readErr := reader.ReadString('\n')
		if readErr != nil {
			return fmt.Errorf("read HTTP proxy headers: %w", readErr)
		}
		if strings.TrimSpace(line) == "" {
			break
		}
	}
	return relay(conn, os.Stdin, io.MultiReader(reader, conn), os.Stdout)
}

func relay(conn net.Conn, input io.Reader, remote io.Reader, output io.Writer) error {
	done := make(chan error, 2)
	go func() { _, err := io.Copy(conn, input); done <- err }()
	go func() { _, err := io.Copy(output, remote); done <- err }()
	err := <-done
	_ = conn.Close()
	return err
}
