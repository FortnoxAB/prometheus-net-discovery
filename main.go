package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/koding/multiconfig"
	"golang.org/x/time/rate"
)

// ExporterConfig configures ports to scan to what filename to save it to.
// if path is set we will try to make a HTTP get and find # TYPE in the first 10 rows of the response to make sure we know its prometheus metrics.
type ExporterConfig []struct {
	port     string
	filename string
	path     string
}

var exporterConfig = ExporterConfig{
	// We only support exporter_exporter at the moment
	{
		port:     "",
		filename: "",
	},
}

var mutex sync.Mutex

func main() {
	config := &Config{}
	multiconfig.MustLoad(&config)
	exporterConfig[0].port = config.ExporterExporterPort

	if err := initLogging(config.Log); err != nil {
		slog.Error("invalid log config", "err", err)
		os.Exit(1)
	}

	networks := strings.Split(config.Networks, ",")

	interval, err := time.ParseDuration(config.Interval)
	if err != nil {
		slog.Error("invalid interval", "interval", config.Interval, "err", err)
		return
	}

	slog.Info("Running with interval", "interval", interval)

	ticker := time.NewTicker(interval)
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGQUIT, syscall.SIGTERM)
	defer cancel()

	trigger := make(chan struct{}, 1)
	go func() {
		startWs(config, ctx, trigger)
		ticker.Stop()
		slog.Info("Shutting down")
	}()

	scheduled := func() {
		if !discoveryRunning.CompareAndSwap(false, true) {
			slog.Warn("Discovery already running, skipping this run")
			return
		}
		runDiscovery(ctx, config, networks)
	}

	scheduled()
	for {
		select {
		case <-ticker.C:
			scheduled()
		case <-trigger:
			runDiscovery(ctx, config, networks)
			ticker.Reset(interval)
		case <-ctx.Done():
			return
		}
	}
}

var discoveryRunning atomic.Bool

// runDiscovery expects the caller to hold discoveryRunning (set with
// CompareAndSwap) and resets it when the scan is done.
func runDiscovery(parentCtx context.Context, config *Config, networks []string) {
	defer discoveryRunning.Store(false)

	slog.Info("Running discovery")

	job := make(chan func(context.Context))
	exporter := make(chan *Address)
	collectorDone := make(chan struct{})
	ctx, cancel := context.WithCancel(parentCtx)
	defer cancel()

	// Rate limiter for HTTP probes (still useful to spread load)
	limiter := rate.NewLimiter(rate.Limit(config.ScanRateLimit), 1)

	var wg sync.WaitGroup
	workerCount := config.Workers
	for i := 0; i < workerCount; i++ {
		wg.Add(1)
		i := i
		go func() {
			defer wg.Done()
			for {
				select {
				case fn, ok := <-job:
					if !ok {
						slog.Debug("worker finished", "worker", i)
						return
					}
					// Wait for rate limiter before processing
					if err := limiter.Wait(ctx); err != nil {
						return
					}
					fn(ctx)
				case <-ctx.Done():
					return
				}
			}
		}()
	}

	go func() {
		for _, v := range networks {
			if ctx.Err() != nil {
				return
			}
			network := strings.TrimSpace(v)
			if network == "" {
				continue
			}
			discoverNetwork(network, job, exporter, config)
		}
		close(job)
	}()

	exporters := make(Exporters)

	go func() {
		defer close(collectorDone)
		for {
			select {
			case address, ok := <-exporter:
				if !ok {
					return
				}
				exporters[address.Exporter] = append(exporters[address.Exporter], *address)
			case <-ctx.Done():
				return
			}
		}
	}()

	wg.Wait()
	close(exporter)
	<-collectorDone

	saveConfigs(ctx, config, exporters)

	slog.Info("discovery done")
}

func saveConfigs(ctx context.Context, config *Config, exporters Exporters) {
	mutex.Lock()
	defer mutex.Unlock()
	for name, addresses := range exporters {
		if ctx.Err() != nil {
			return
		}
		err := writeFileSDConfig(config, name, addresses)
		if err != nil {
			slog.Error("failed to write file_sd config", "exporter", name, "err", err)
			continue
		}
	}
}

var vipRegexp = regexp.MustCompile(`^.+-vip(\d+)?\.`)

func isVip(name string) bool {
	return vipRegexp.MatchString(name)
}

// isNetworkOrBroadcast checks if the IP is the network address or broadcast address of the given subnet.
// Note: IPv6 addresses always return false as IPv6 doesn't have broadcast addresses.
// For IPv6, this function only filters the all-zeros network address.
func isNetworkOrBroadcast(ip net.IP, ipnet *net.IPNet) bool {
	// Try IPv4 first
	ipv4 := ip.To4()
	if ipv4 != nil {
		// Get network address
		networkIP := ipv4.Mask(ipnet.Mask)

		// Calculate broadcast address
		broadcast := make(net.IP, len(networkIP))
		for i := range networkIP {
			broadcast[i] = networkIP[i] | ^ipnet.Mask[i]
		}

		return ipv4.Equal(networkIP) || ipv4.Equal(broadcast)
	}

	// For IPv6, check if it's the network address (IPv6 doesn't have broadcast)
	networkIP := ip.Mask(ipnet.Mask)
	return ip.Equal(networkIP)
}

func discoverNetwork(network string, queue chan func(context.Context), exporter chan *Address, config *Config) {
	networkip, ipnet, err := net.ParseCIDR(network)
	if err != nil {
		slog.Error("network CIDR could not be parsed", "network", network, "err", err)
		os.Exit(1)
	}

	skippedCount := 0
	for ip := networkip.Mask(ipnet.Mask); ipnet.Contains(ip); inc(ip) {
		// Skip network and broadcast addresses if configured
		currentIP := make(net.IP, len(ip))
		copy(currentIP, ip)
		if config.SkipNetworkBroadcast && isNetworkOrBroadcast(currentIP, ipnet) {
			skippedCount++
			continue
		}

		network := network
		ip := ip.String()
		queue <- func(ctx context.Context) {
			for _, data := range exporterConfig {
				if ctx.Err() != nil {
					return
				}
				port := data.port
				slog.Debug("scanning port", "ip", ip, "port", port)

				exporters, err := checkExporterExporter(ctx, ip, port)
				if err != nil {
					if !errors.Is(err, context.DeadlineExceeded) && !IsTimeout(err) {
						slog.Debug("error fetching from exporter_exporter", "ip", ip, "port", port, "err", err)
					}
					slog.Debug("port was not open", "ip", ip, "port", port)
					continue
				}

				slog.Info("target is alive", "target", net.JoinHostPort(ip, port))
				addr, _ := net.DefaultResolver.LookupAddr(ctx, ip) // #nosec
				hostname := strings.TrimRight(getFirst(addr), ".")
				if hostname == "" {
					slog.Debug("skipping target: missing reverse record", "ip", ip)
					continue
				}
				if isVip(hostname) && !strings.HasPrefix(hostname, "k8s-") {
					slog.Info("skipping vip", "host", hostname, "ip", ip)
					continue
				}

				if len(exporters) > 0 {
					for _, filename := range exporters {
						a := Address{
							IP:       strings.TrimSpace(ip),
							Hostname: strings.TrimSpace(hostname),
							Subnet:   strings.TrimSpace(network),
							Exporter: filename,
							Port:     port,
						}
						select {
						case exporter <- &a:
						case <-ctx.Done():
							return
						}
					}
				}
			}
		}
	}
	if skippedCount > 0 {
		slog.Debug("skipped network/broadcast addresses", "count", skippedCount, "network", network)
	}
}

func getOldGroups(path string) ([]Group, error) {
	file, err := os.Open(path) // #nosec
	if os.IsNotExist(err) {
		return nil, nil // ignore if files not found
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()

	oldGroups := []Group{}
	err = json.NewDecoder(file).Decode(&oldGroups)
	if errors.Is(err, io.EOF) { // Ignore empty files
		return nil, nil
	}
	return oldGroups, err
}

func writeFileSDConfig(config *Config, exporterName string, addresses []Address) error {
	path := filepath.Join(config.FileSdPath, exporterName+".json")

	if _, err := os.Stat(config.FileSdPath); os.IsNotExist(err) {
		if err := os.MkdirAll(config.FileSdPath, 0755); err != nil {
			return fmt.Errorf("failed to create directory: %w", err)
		}
	}

	groups := []Group{}

	for _, v := range addresses {
		group := Group{
			Targets: []string{net.JoinHostPort(v.IP, v.Port)},
			Labels: map[string]string{
				"subnet": v.Subnet,
				"host":   v.Hostname,
			},
		}
		if v.Port == config.ExporterExporterPort {
			group.Labels["__metrics_path__"] = "/proxy"
			group.Labels["__param_module"] = exporterName
		}
		groups = append(groups, group)
	}

	previous, err := getOldGroups(path)
	if err != nil {
		return err
	}

	// Dont remove targets if they happened to be down at the moment
	for _, prev := range previous {
		exists := false
		for _, current := range groups {
			if getFirst(current.Targets) == getFirst(prev.Targets) {
				exists = true
			}
		}
		if !exists {
			slog.Error("target was removed, keeping it anyway; to remove it, delete it from the file manually", "target", prev.Targets[0], "host", prev.Labels["host"], "file", path)
			groups = append(groups, prev)
		}
	}

	return writeJSON(path, groups)
}
