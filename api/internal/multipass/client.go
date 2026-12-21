package multipass

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"cloudpass/internal/logger"
	"cloudpass/internal/models"
)

type Client interface {
	Authenticate(passphrase string) error
	ListInstances() ([]models.Instance, error)
	GetInstance(name string) (*models.Instance, error)
	GetAllInstancesInfo() ([]models.Instance, error)
	GetInstanceResources(name string) (*models.InstanceResources, error)
	GetInstanceIP(name string) (string, error)
	CreateInstance(opts models.CreateInstanceRequest) (*models.Instance, error)
	LaunchInstanceBackground(opts models.CreateInstanceRequest) (<-chan error, error)
	WaitForInstance(name string, timeout time.Duration, launchDone <-chan error) (*models.Instance, error)
	StartInstance(name string) error
	StopInstance(name string) error
	RestartInstance(name string) error
	SuspendInstance(name string) error
	ResumeInstance(name string) error
	DeleteInstance(name string) error
	RecoverInstance(name string) error
	PurgeDeleted() error
	ListImages() ([]models.Image, error)
	ListNetworks() ([]models.Network, error)
	CreateNetwork(name string, mode string, mac string) error
	DeleteNetwork(name string) error
	MountInstance(instanceName string, sourcePath string, targetPath string, opts MountOptions) error
	UnmountInstance(instanceName string, targetPath string) error
	UploadFile(instanceName string, localPath string, targetPath string) error
	CreateSnapshot(instanceName string, snapshotName string, comment string) error
	RestoreSnapshot(instanceName string, snapshotName string) error
	ListSnapshots(instanceName string) ([]models.Snapshot, error)
	DeleteSnapshot(instanceName string, snapshotName string) error
	ExportInstance(instanceName string, outputPath string) (string, error)
	ImportInstance(imagePath string, name string, cpus int, memory string, disk string) (*models.Instance, error)
	GetHostInfo() (*models.HostInfo, error)
	SetInstanceResources(name string, cpus int, memory string, disk string) error
	SetTimeout(timeoutSec int)
}

type resourceCacheEntry struct {
	resources *models.InstanceResources
	expires   time.Time
}

const resourceCacheTTL = 5 * time.Minute

type multipassClient struct {
	timeout       time.Duration
	resourceMu    sync.Mutex
	resourceCache map[string]resourceCacheEntry
}

func NewClient(timeoutSec int) Client {
	return &multipassClient{
		timeout:       time.Duration(timeoutSec) * time.Second,
		resourceCache: make(map[string]resourceCacheEntry),
	}
}

func (c *multipassClient) SetTimeout(timeoutSec int) {
	c.timeout = time.Duration(timeoutSec) * time.Second
}

func (c *multipassClient) Authenticate(passphrase string) error {
	if passphrase == "" {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()

	logger.Multipass.Load().Debug().Msg("authenticating with multipass")
	cmd := exec.CommandContext(ctx, "multipass", "authenticate")
	cmd.Stdin = strings.NewReader(passphrase)
	_, err := cmd.Output()
	if err != nil {
		logger.Multipass.Load().Error().Err(err).Msg("multipass authentication failed")
		return fmt.Errorf("authentication failed: %w", err)
	}

	logger.Multipass.Load().Info().Msg("multipass authenticated successfully")
	return nil
}

func (c *multipassClient) ListInstances() ([]models.Instance, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()

	logger.Multipass.Load().Debug().Msg("executing: multipass list")
	cmd := exec.CommandContext(ctx, "multipass", "list", "--format", "json")
	output, err := cmd.Output()
	if err != nil {
		logger.Multipass.Load().Error().Err(err).Msg("failed to list instances")
		return nil, fmt.Errorf("failed to list instances: %w", err)
	}

	var result struct {
		List []struct {
			Name  string `json:"name"`
			State string `json:"state"`
		} `json:"list"`
	}

	if err := json.Unmarshal(output, &result); err != nil {
		return nil, fmt.Errorf("failed to parse list output: %w", err)
	}

	instances := make([]models.Instance, 0, len(result.List))
	for _, item := range result.List {
		instances = append(instances, models.Instance{
			Name:  item.Name,
			State: item.State,
		})
	}

	return instances, nil
}

func (c *multipassClient) GetInstance(name string) (*models.Instance, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()

	logger.Multipass.Load().Debug().Str("name", name).Msg("executing: multipass info")
	cmd := exec.CommandContext(ctx, "multipass", "info", name, "--format", "json")
	output, err := cmd.Output()
	if err != nil {
		if strings.Contains(err.Error(), "does not exist") {
			logger.Multipass.Load().Warn().Str("name", name).Msg("instance not found")
			return nil, fmt.Errorf("instance %q not found", name)
		}
		logger.Multipass.Load().Error().Err(err).Str("name", name).Msg("failed to get instance info")
		return nil, fmt.Errorf("failed to get instance info: %w", err)
	}

	var raw struct {
		Info map[string]json.RawMessage `json:"info"`
	}

	if err := json.Unmarshal(output, &raw); err != nil {
		return nil, fmt.Errorf("failed to parse info output: %w", err)
	}

	instanceData, ok := raw.Info[name]
	if !ok {
		return nil, fmt.Errorf("instance %q not found", name)
	}

	return c.parseInstanceInfo(name, instanceData)
}

// GetAllInstancesInfo returns full details for every instance in a single
// daemon call. It exists for network-usage analysis, which needs the
// per-instance IPs that ListInstances does not provide.
func (c *multipassClient) GetAllInstancesInfo() ([]models.Instance, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()

	logger.Multipass.Load().Debug().Msg("executing: multipass info (all instances)")
	cmd := exec.CommandContext(ctx, "multipass", "info", "--format", "json")
	output, err := cmd.Output()
	if err != nil {
		logger.Multipass.Load().Error().Err(err).Msg("failed to get all instances info")
		return nil, fmt.Errorf("failed to get all instances info: %w", err)
	}

	var raw struct {
		Info map[string]json.RawMessage `json:"info"`
	}
	if err := json.Unmarshal(output, &raw); err != nil {
		return nil, fmt.Errorf("failed to parse info output: %w", err)
	}

	instances := make([]models.Instance, 0, len(raw.Info))
	for name, data := range raw.Info {
		instance, err := c.parseInstanceInfo(name, data)
		if err != nil {
			logger.Multipass.Load().Warn().Err(err).Str("name", name).Msg("failed to parse instance data, skipping")
			continue
		}
		instances = append(instances, *instance)
	}
	sort.Slice(instances, func(a, b int) bool { return instances[a].Name < instances[b].Name })

	return instances, nil
}

func (c *multipassClient) parseInstanceInfo(name string, instanceData json.RawMessage) (*models.Instance, error) {
	var i struct {
		Name     string   `json:"name"`
		State    string   `json:"state"`
		IPv4     []string `json:"ipv4"`
		IPv6     []string `json:"ipv6"`
		CPUCount string   `json:"cpu_count"`
		Memory   struct {
			Total uint64 `json:"total"`
			Used  uint64 `json:"used"`
		} `json:"memory"`
		Disks map[string]struct {
			Total string `json:"total"`
			Used  string `json:"used"`
		} `json:"disks"`
		Image   string `json:"image_release"`
		Release string `json:"release"`
		Mounts  map[string]struct {
			SourcePath string `json:"source_path"`
			TargetPath string `json:"target_path"`
		} `json:"mounts"`
		Load    []float64 `json:"load"`
		Network map[string]struct {
			IPv4 string `json:"ipv4"`
			IPv6 string `json:"ipv6"`
		} `json:"network"`
	}

	if err := json.Unmarshal(instanceData, &i); err != nil {
		return nil, fmt.Errorf("failed to parse instance data: %w", err)
	}

	memBytes := i.Memory.Total
	var diskBytes uint64
	for _, disk := range i.Disks {
		diskBytes = parseBytes(disk.Total)
		break // Use first disk
	}

	instance := &models.Instance{
		Name:    name,
		State:   i.State,
		IPv4:    i.IPv4,
		IPv6:    i.IPv6,
		CPU:     parseCPU(i.CPUCount),
		Memory:  formatBytes(memBytes),
		Disk:    formatBytes(diskBytes),
		Image:   i.Image,
		Release: i.Release,
		Load:    i.Load,
		Mounts:  make([]models.Mount, 0),
		Network: make(map[string]models.NetworkInfo),
	}

	for targetPath, m := range i.Mounts {
		instance.Mounts = append(instance.Mounts, models.Mount{
			Source: m.SourcePath,
			Target: targetPath,
		})
	}

	for netName, net := range i.Network {
		instance.Network[netName] = models.NetworkInfo{
			IPv4: net.IPv4,
			IPv6: net.IPv6,
		}
	}

	// For stopped instances, multipass info may return empty/zero values for resources
	// Fall back to multipass get to get the configured values
	if instance.CPU == 0 || memBytes == 0 || diskBytes == 0 {
		resources, err := c.GetInstanceResources(name)
		if err == nil {
			if instance.CPU == 0 && resources.CPUs > 0 {
				instance.CPU = resources.CPUs
			}
			if memBytes == 0 && resources.Memory != "" {
				instance.Memory = resources.Memory
			}
			if diskBytes == 0 && resources.Disk != "" {
				instance.Disk = resources.Disk
			}
		}
	}

	return instance, nil
}

func (c *multipassClient) GetInstanceResources(name string) (*models.InstanceResources, error) {
	c.resourceMu.Lock()
	if entry, ok := c.resourceCache[name]; ok && time.Now().Before(entry.expires) {
		resources := *entry.resources
		c.resourceMu.Unlock()
		logger.Multipass.Load().Debug().Str("name", name).Msg("using cached instance resources")
		return &resources, nil
	}
	c.resourceMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()

	resources := &models.InstanceResources{}
	var lastErr error

	cpusCmd := exec.CommandContext(ctx, "multipass", "get", fmt.Sprintf("local.%s.cpus", name))
	cpusOutput, err := cpusCmd.Output()
	if err != nil {
		lastErr = err
		logger.Multipass.Load().Debug().Str("name", name).Err(err).Msg("failed to get CPU config")
	} else {
		cpus, err := strconv.Atoi(strings.TrimSpace(string(cpusOutput)))
		if err != nil {
			logger.Multipass.Load().Warn().Str("name", name).Err(err).Msg("failed to parse CPU config")
		} else {
			resources.CPUs = cpus
		}
	}

	memoryCmd := exec.CommandContext(ctx, "multipass", "get", fmt.Sprintf("local.%s.memory", name))
	memoryOutput, err := memoryCmd.Output()
	if err != nil {
		lastErr = err
		logger.Multipass.Load().Debug().Str("name", name).Err(err).Msg("failed to get memory config")
	} else {
		resources.Memory = strings.TrimSpace(string(memoryOutput))
	}

	diskCmd := exec.CommandContext(ctx, "multipass", "get", fmt.Sprintf("local.%s.disk", name))
	diskOutput, err := diskCmd.Output()
	if err != nil {
		lastErr = err
		logger.Multipass.Load().Debug().Str("name", name).Err(err).Msg("failed to get disk config")
	} else {
		resources.Disk = strings.TrimSpace(string(diskOutput))
	}

	logger.Multipass.Load().Debug().
		Str("name", name).
		Int("cpus", resources.CPUs).
		Str("memory", resources.Memory).
		Str("disk", resources.Disk).
		Msg("got instance resources config")

	if lastErr == nil {
		cached := *resources
		c.resourceMu.Lock()
		if c.resourceCache == nil {
			c.resourceCache = make(map[string]resourceCacheEntry)
		}
		c.resourceCache[name] = resourceCacheEntry{
			resources: &cached,
			expires:   time.Now().Add(resourceCacheTTL),
		}
		c.resourceMu.Unlock()
	}

	return resources, lastErr
}

func (c *multipassClient) invalidateInstanceResources(name string) {
	c.resourceMu.Lock()
	delete(c.resourceCache, name)
	c.resourceMu.Unlock()
}

func (c *multipassClient) clearInstanceResourcesCache() {
	c.resourceMu.Lock()
	c.resourceCache = make(map[string]resourceCacheEntry)
	c.resourceMu.Unlock()
}

func (c *multipassClient) GetInstanceIP(name string) (string, error) {
	instance, err := c.GetInstance(name)
	if err != nil {
		return "", err
	}

	if len(instance.IPv4) == 0 {
		return "", fmt.Errorf("instance has no IPv4 address")
	}

	return instance.IPv4[0], nil
}

func (c *multipassClient) CreateInstance(opts models.CreateInstanceRequest) (*models.Instance, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()

	args := []string{"launch"}

	if opts.Image != "" {
		args = append(args, opts.Image)
	}

	args = append(args, "--timeout", fmt.Sprintf("%d", int(c.timeout.Seconds())))

	if opts.Name != "" {
		args = append(args, "--name", opts.Name)
	}
	if opts.CPUs > 0 {
		args = append(args, "--cpus", fmt.Sprintf("%d", opts.CPUs))
	}
	if opts.Memory != "" {
		args = append(args, "--memory", opts.Memory)
	}
	if opts.Disk != "" {
		args = append(args, "--disk", opts.Disk)
	}
	if opts.Network != "" {
		args = append(args, "--network", opts.Network)
	}
	if opts.CloudInit != "" {
		args = append(args, "--cloud-init", "-")
	}

	if opts.Image != "" {
		logger.Multipass.Load().Info().Str("image", opts.Image).Msg("starting instance creation with image")
	} else {
		logger.Multipass.Load().Info().Msg("starting instance creation with default image")
	}

	cmd := exec.CommandContext(ctx, "multipass", args...)
	output, err := cmd.Output()
	if err != nil {
		logger.Multipass.Load().Error().Err(err).Str("name", opts.Name).Msg("failed to create instance")
		return nil, fmt.Errorf("failed to create instance: %w", err)
	}

	logger.Multipass.Load().Info().Str("name", opts.Name).Msg("instance creation command completed, fetching instance info")

	outputStr := string(output)
	if strings.Contains(outputStr, "Launched:") {
		parts := strings.Split(outputStr, ":")
		if len(parts) >= 2 {
			name := strings.TrimSpace(parts[1])
			logger.Multipass.Load().Info().Str("name", name).Msg("instance launched, retrieving details")
			instance, err := c.GetInstance(name)
			if err != nil {
				logger.Multipass.Load().Error().Err(err).Str("name", name).Msg("failed to get instance details after launch")
				return nil, fmt.Errorf("failed to get instance: %w", err)
			}
			logger.Multipass.Load().Info().Str("name", instance.Name).Str("state", instance.State).Msg("instance ready")
			return instance, nil
		}
	}

	logger.Multipass.Load().Info().Str("name", opts.Name).Msg("retrieving instance info")
	instance, err := c.GetInstance(opts.Name)
	if err != nil {
		logger.Multipass.Load().Error().Err(err).Str("name", opts.Name).Msg("failed to get instance info")
		return nil, fmt.Errorf("failed to get instance: %w", err)
	}
	logger.Multipass.Load().Info().Str("name", instance.Name).Str("state", instance.State).Msg("instance ready")
	return instance, nil
}

func (c *multipassClient) LaunchInstanceBackground(opts models.CreateInstanceRequest) (<-chan error, error) {
	args := []string{"launch"}

	if opts.Image != "" {
		args = append(args, opts.Image)
	}

	args = append(args, "--timeout", fmt.Sprintf("%d", int(c.timeout.Seconds())))

	if opts.Name != "" {
		args = append(args, "--name", opts.Name)
	}
	if opts.CPUs > 0 {
		args = append(args, "--cpus", fmt.Sprintf("%d", opts.CPUs))
	}
	if opts.Memory != "" {
		args = append(args, "--memory", opts.Memory)
	}
	if opts.Disk != "" {
		args = append(args, "--disk", opts.Disk)
	}
	if opts.Network != "" {
		args = append(args, "--network", opts.Network)
	}
	if opts.CloudInit != "" {
		args = append(args, "--cloud-init", "-")
	}

	if opts.Image != "" {
		logger.Multipass.Load().Info().Str("image", opts.Image).Str("name", opts.Name).Msg("starting instance creation in background")
	} else {
		logger.Multipass.Load().Info().Str("name", opts.Name).Msg("starting instance creation in background with default image")
	}

	cmd := exec.Command("multipass", args...)
	cmd.WaitDelay = 2 * time.Second
	// Capture both streams so a failed launch can report multipass's real
	// error instead of the launch itself being silently discarded.
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Start(); err != nil {
		logger.Multipass.Load().Error().Err(err).Str("name", opts.Name).Msg("failed to start multipass launch")
		return nil, fmt.Errorf("failed to start instance creation: %w", err)
	}

	logger.Multipass.Load().Info().Str("name", opts.Name).Msg("instance launch started in background")

	done := make(chan error, 1)
	go func() {
		waitErr := cmd.Wait()
		if waitErr != nil {
			msg := strings.TrimSpace(output.String())
			if msg != "" {
				waitErr = fmt.Errorf("multipass launch failed: %s (%w)", msg, waitErr)
			} else {
				waitErr = fmt.Errorf("multipass launch failed: %w", waitErr)
			}
			logger.Multipass.Load().Error().Err(waitErr).Str("name", opts.Name).Msg("multipass launch exited with error")
		} else {
			logger.Multipass.Load().Info().Str("name", opts.Name).Msg("multipass launch command completed")
		}
		done <- waitErr
	}()

	return done, nil
}

func instanceIsReady(instance *models.Instance) bool {
	return instance != nil && instance.State == "Running" && len(instance.IPv4) > 0
}

func (c *multipassClient) WaitForInstance(name string, timeout time.Duration, launchDone <-chan error) (*models.Instance, error) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	deadline := time.NewTimer(timeout)
	defer deadline.Stop()

	logger.Multipass.Load().Info().Str("name", name).Msg("waiting for instance to be created")

	type pollResult struct {
		instance *models.Instance
		found    bool
		state    string
		err      error
	}

	poll := func() pollResult {
		instances, err := c.ListInstances()
		if err != nil {
			logger.Multipass.Load().Warn().Err(err).Str("name", name).Msg("failed to list instances, retrying")
			return pollResult{err: err}
		}

		found := false
		state := ""
		for _, inst := range instances {
			if inst.Name == name {
				found = true
				state = inst.State
				break
			}
		}
		if !found {
			logger.Multipass.Load().Debug().Str("name", name).Msg("instance not yet created, waiting...")
			return pollResult{}
		}
		if state != "Running" {
			logger.Multipass.Load().Debug().Str("name", name).Str("state", state).Msg("instance exists but is not running yet, waiting...")
			return pollResult{found: true, state: state}
		}

		instance, err := c.GetInstance(name)
		if err != nil {
			logger.Multipass.Load().Warn().Err(err).Str("name", name).Msg("failed to get instance details, retrying")
			return pollResult{found: true, state: state, err: err}
		}
		if len(instance.IPv4) == 0 {
			logger.Multipass.Load().Debug().Str("name", name).Str("state", instance.State).Msg("instance is running but has no IPv4 address yet, waiting...")
			return pollResult{found: true, state: instance.State}
		}
		if !instanceIsReady(instance) {
			logger.Multipass.Load().Debug().Str("name", name).Str("state", instance.State).Msg("instance is not ready yet, waiting...")
			return pollResult{found: true, state: instance.State}
		}

		logger.Multipass.Load().Info().Str("name", name).Str("state", instance.State).Msg("instance ready")
		return pollResult{instance: instance, found: true, state: instance.State}
	}

	var launchErr error
	for {
		select {
		case <-deadline.C:
			result := poll()
			if result.instance != nil {
				return result.instance, nil
			}
			logger.Multipass.Load().Error().Str("name", name).Msg("instance creation timed out")

			if result.err != nil {
				if launchErr != nil {
					return nil, fmt.Errorf("instance creation timed out after %v (could not verify instance state: %v): %w", timeout, result.err, launchErr)
				}
				return nil, fmt.Errorf("instance creation timed out after %v (could not verify instance state: %v)", timeout, result.err)
			}
			if result.found {
				if launchErr != nil {
					return nil, fmt.Errorf("instance %q exists but did not become Running with an IPv4 address within %v (state: %s): %w", name, timeout, result.state, launchErr)
				}
				return nil, fmt.Errorf("instance %q exists but did not become Running with an IPv4 address within %v (state: %s)", name, timeout, result.state)
			}
			if launchErr != nil {
				return nil, launchErr
			}
			return nil, fmt.Errorf("instance creation timed out after %v: instance %q was not created", timeout, name)

		case waitErr, ok := <-launchDone:
			if !ok {
				launchDone = nil
				continue
			}
			launchDone = nil
			if waitErr != nil {
				launchErr = waitErr
				logger.Multipass.Load().Error().Err(waitErr).Str("name", name).Msg("multipass launch exited with error")
				result := poll()
				if result.instance != nil {
					return result.instance, nil
				}
				// A failed launch whose name is absent, or already in a
				// non-booting state, will not become ready later; surface the
				// multipass error instead of waiting out the full timeout.
				if result.err == nil &&
					(!result.found || (result.state != "Starting" && result.state != "Running")) {
					return nil, launchErr
				}
				logger.Multipass.Load().Warn().Str("name", name).Str("state", result.state).Msg("multipass launch exited with error but instance exists or state could not be confirmed; continuing to wait")
				continue
			}
			logger.Multipass.Load().Info().Str("name", name).Msg("multipass launch command exited successfully")
			result := poll()
			if result.instance != nil {
				return result.instance, nil
			}

		case <-ticker.C:
			result := poll()
			if result.instance != nil {
				return result.instance, nil
			}
		}
	}
}

func (c *multipassClient) StartInstance(name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()

	logger.Multipass.Load().Debug().Str("name", name).Msg("starting instance")
	cmd := exec.CommandContext(ctx, "multipass", "start", name)
	_, err := cmd.Output()
	if err != nil {
		logger.Multipass.Load().Error().Err(err).Str("name", name).Msg("failed to start instance")
		return fmt.Errorf("failed to start instance: %w", err)
	}

	logger.Multipass.Load().Info().Str("name", name).Msg("instance started")
	return nil
}

func (c *multipassClient) StopInstance(name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()

	logger.Multipass.Load().Debug().Str("name", name).Msg("stopping instance")
	cmd := exec.CommandContext(ctx, "multipass", "stop", name)
	_, err := cmd.Output()
	if err != nil {
		logger.Multipass.Load().Error().Err(err).Str("name", name).Msg("failed to stop instance")
		return fmt.Errorf("failed to stop instance: %w", err)
	}

	logger.Multipass.Load().Info().Str("name", name).Msg("instance stopped")
	return nil
}

func (c *multipassClient) RestartInstance(name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()

	logger.Multipass.Load().Debug().Str("name", name).Msg("restarting instance")
	cmd := exec.CommandContext(ctx, "multipass", "restart", name)
	_, err := cmd.Output()
	if err != nil {
		logger.Multipass.Load().Error().Err(err).Str("name", name).Msg("failed to restart instance")
		return fmt.Errorf("failed to restart instance: %w", err)
	}

	logger.Multipass.Load().Info().Str("name", name).Msg("instance restarted")
	return nil
}

func (c *multipassClient) DeleteInstance(name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()

	logger.Multipass.Load().Info().Str("name", name).Msg("deleting instance")
	cmd := exec.CommandContext(ctx, "multipass", "delete", name)
	_, err := cmd.Output()
	if err != nil {
		logger.Multipass.Load().Error().Err(err).Str("name", name).Msg("failed to delete instance")
		return fmt.Errorf("failed to delete instance: %w", err)
	}

	c.invalidateInstanceResources(name)
	logger.Multipass.Load().Info().Str("name", name).Msg("instance deleted")
	return nil
}

func (c *multipassClient) RecoverInstance(name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()

	logger.Multipass.Load().Info().Str("name", name).Msg("recovering instance")
	cmd := exec.CommandContext(ctx, "multipass", "recover", name)
	if out, err := cmd.CombinedOutput(); err != nil {
		// Multipass reports errors on stderr, which Output() would drop.
		if strings.Contains(string(out), "not found") || strings.Contains(string(out), "does not exist") {
			return fmt.Errorf("instance %q not found", name)
		}
		logger.Multipass.Load().Error().Err(err).Str("name", name).Msg("failed to recover instance")
		return fmt.Errorf("failed to recover instance: %w", err)
	}

	logger.Multipass.Load().Info().Str("name", name).Msg("instance recovered")
	return nil
}

func (c *multipassClient) SuspendInstance(name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()

	logger.Multipass.Load().Debug().Str("name", name).Msg("suspending instance")
	cmd := exec.CommandContext(ctx, "multipass", "suspend", name)
	_, err := cmd.Output()
	if err != nil {
		logger.Multipass.Load().Error().Err(err).Str("name", name).Msg("failed to suspend instance")
		return fmt.Errorf("failed to suspend instance: %w", err)
	}

	logger.Multipass.Load().Info().Str("name", name).Msg("instance suspended")
	return nil
}

func (c *multipassClient) ResumeInstance(name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()

	logger.Multipass.Load().Debug().Str("name", name).Msg("resuming instance")
	cmd := exec.CommandContext(ctx, "multipass", "start", name)
	_, err := cmd.Output()
	if err != nil {
		logger.Multipass.Load().Error().Err(err).Str("name", name).Msg("failed to resume instance")
		return fmt.Errorf("failed to resume instance: %w", err)
	}

	logger.Multipass.Load().Info().Str("name", name).Msg("instance resumed")
	return nil
}

func (c *multipassClient) CreateNetwork(name string, mode string, mac string) error {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()

	args := []string{"networks", "create"}
	if mode != "" {
		args = append(args, "--mode", mode)
	}
	if mac != "" {
		args = append(args, "--mac", mac)
	}
	args = append(args, name)

	logger.Multipass.Load().Info().Str("name", name).Str("mode", mode).Msg("creating network")
	cmd := exec.CommandContext(ctx, "multipass", args...)
	_, err := cmd.Output()
	if err != nil {
		logger.Multipass.Load().Error().Err(err).Str("name", name).Msg("failed to create network")
		return fmt.Errorf("failed to create network: %w", err)
	}

	logger.Multipass.Load().Info().Str("name", name).Msg("network created")
	return nil
}

func (c *multipassClient) DeleteNetwork(name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()

	logger.Multipass.Load().Info().Str("name", name).Msg("deleting network")
	cmd := exec.CommandContext(ctx, "multipass", "networks", "delete", name)
	_, err := cmd.Output()
	if err != nil {
		logger.Multipass.Load().Error().Err(err).Str("name", name).Msg("failed to delete network")
		return fmt.Errorf("failed to delete network: %w", err)
	}

	logger.Multipass.Load().Info().Str("name", name).Msg("network deleted")
	return nil
}

func (c *multipassClient) ListImages() ([]models.Image, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()

	logger.Multipass.Load().Debug().Msg("listing images")
	cmd := exec.CommandContext(ctx, "multipass", "find", "--format", "json")
	output, err := cmd.Output()
	if err != nil {
		logger.Multipass.Load().Error().Err(err).Msg("failed to list images")
		return nil, fmt.Errorf("failed to list images: %w", err)
	}

	var raw struct {
		Images map[string]json.RawMessage `json:"images"`
	}
	if err := json.Unmarshal(output, &raw); err != nil {
		logger.Multipass.Load().Error().Err(err).Msg("failed to parse images")
		return nil, fmt.Errorf("failed to parse images: %w", err)
	}

	images := make([]models.Image, 0, len(raw.Images))
	for alias, data := range raw.Images {
		var img models.Image
		if err := json.Unmarshal(data, &img); err != nil {
			logger.Multipass.Load().Warn().Str("alias", alias).Err(err).Msg("failed to parse image data")
			continue
		}
		img.Alias = alias
		images = append(images, img)
	}

	logger.Multipass.Load().Debug().Int("count", len(images)).Msg("listed images")
	return images, nil
}

func (c *multipassClient) ListNetworks() ([]models.Network, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()

	logger.Multipass.Load().Debug().Msg("listing networks")
	cmd := exec.CommandContext(ctx, "multipass", "networks", "--format", "json")
	output, err := cmd.Output()
	if err != nil {
		logger.Multipass.Load().Error().Err(err).Msg("failed to list networks")
		return nil, fmt.Errorf("failed to list networks: %w", err)
	}

	var result struct {
		Networks []models.Network `json:"list"`
	}
	if err := json.Unmarshal(output, &result); err != nil {
		logger.Multipass.Load().Error().Err(err).Msg("failed to parse networks")
		return nil, fmt.Errorf("failed to parse networks: %w", err)
	}

	logger.Multipass.Load().Debug().Int("count", len(result.Networks)).Msg("listed networks")
	return result.Networks, nil
}

// MountOptions tunes a host-directory mount. Type is "classic" (SSHFS,
// works on all backends) or "native" (hypervisor mounts, Hyper-V/QEMU
// only); empty means classic, the multipass server default. UIDMap/GIDMap
// are optional "host:instance" numeric mappings.
type MountOptions struct {
	Type   string
	UIDMap string
	GIDMap string
}

// validateIDMap checks an optional "host:instance" numeric ID mapping for
// multipass --uid-map/--gid-map flags.
func validateIDMap(flag, mapping string) error {
	if mapping == "" {
		return nil
	}
	parts := strings.Split(mapping, ":")
	if len(parts) != 2 {
		return fmt.Errorf("invalid %s %q: must be host:instance IDs", flag, mapping)
	}
	for _, part := range parts {
		id, err := strconv.Atoi(part)
		if err != nil || id < 0 {
			return fmt.Errorf("invalid %s %q: must be host:instance IDs", flag, mapping)
		}
	}
	return nil
}

func (c *multipassClient) MountInstance(instanceName string, sourcePath string, targetPath string, opts MountOptions) error {
	if strings.HasPrefix(sourcePath, "~") {
		return fmt.Errorf("source path %q must be absolute (shell ~ is not expanded)", sourcePath)
	}
	if !filepath.IsAbs(sourcePath) {
		return fmt.Errorf("source path %q must be absolute", sourcePath)
	}
	info, err := os.Stat(sourcePath)
	if os.IsNotExist(err) {
		return fmt.Errorf("source path %q does not exist", sourcePath)
	} else if err != nil {
		return fmt.Errorf("cannot access source path %q: %w", sourcePath, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("source path %q is not a directory", sourcePath)
	}

	mountType := opts.Type
	if mountType == "" {
		mountType = "classic"
	}
	if mountType != "classic" && mountType != "native" {
		return fmt.Errorf("invalid mount type %q: must be classic or native", opts.Type)
	}
	if err := validateIDMap("uid-map", opts.UIDMap); err != nil {
		return err
	}
	if err := validateIDMap("gid-map", opts.GIDMap); err != nil {
		return err
	}

	instance, err := c.GetInstance(instanceName)
	if err != nil {
		return fmt.Errorf("failed to get instance: %w", err)
	}
	if instance == nil {
		return fmt.Errorf("instance %q not found", instanceName)
	}
	if instance.State != "Running" {
		return fmt.Errorf("instance %q is not running (current state: %s)", instanceName, instance.State)
	}

	// Best-effort: multipass creates/overlays the target itself, so a mkdir
	// failure must not block the mount — just record it for diagnostics.
	if err := c.ensureTargetPath(instanceName, targetPath); err != nil {
		logger.Multipass.Load().Warn().
			Err(err).
			Str("instance", instanceName).
			Str("target", targetPath).
			Msg("pre-creating mount target failed, proceeding anyway")
	}

	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()

	// Classic is the multipass server default, so only pass --type when the
	// caller explicitly asked for native (keeps older servers working).
	args := []string{"mount"}
	if mountType == "native" {
		args = append(args, "--type", "native")
	}
	if opts.UIDMap != "" {
		args = append(args, "--uid-map", opts.UIDMap)
	}
	if opts.GIDMap != "" {
		args = append(args, "--gid-map", opts.GIDMap)
	}
	args = append(args, sourcePath, instanceName+":"+targetPath)

	logger.Multipass.Load().Info().
		Str("instance", instanceName).
		Str("source", sourcePath).
		Str("target", targetPath).
		Str("type", mountType).
		Msg("mounting directory")

	cmd := exec.CommandContext(ctx, "multipass", args...)
	var stderrOut string
	_, err = cmd.Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			stderrOut = string(exitErr.Stderr)
			logger.Multipass.Load().Error().
				Err(err).
				Str("instance", instanceName).
				Str("stderr", stderrOut).
				Msg("failed to mount directory")
			return fmt.Errorf("failed to mount directory: %s", stderrOut)
		}
		logger.Multipass.Load().Error().
			Err(err).
			Str("instance", instanceName).
			Msg("failed to mount directory")
		return fmt.Errorf("failed to mount directory: %w", err)
	}

	logger.Multipass.Load().Info().
		Str("instance", instanceName).
		Str("target", targetPath).
		Msg("directory mounted")
	return nil
}

func (c *multipassClient) ensureTargetPath(instanceName string, targetPath string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	mkdirCmd := exec.CommandContext(ctx, "multipass", "exec", instanceName, "--", "mkdir", "-p", targetPath)
	if err := mkdirCmd.Run(); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			stderr := string(exitErr.Stderr)
			return fmt.Errorf("failed to create target path %q in instance: %s", targetPath, stderr)
		}
		return fmt.Errorf("failed to create target path %q in instance: %w", targetPath, err)
	}

	return nil
}

func (c *multipassClient) UnmountInstance(instanceName string, targetPath string) error {
	instance, err := c.GetInstance(instanceName)
	if err != nil {
		return fmt.Errorf("failed to get instance: %w", err)
	}
	if instance == nil {
		return fmt.Errorf("instance %q not found", instanceName)
	}

	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()

	args := []string{"umount", instanceName + ":" + targetPath}

	logger.Multipass.Load().Info().
		Str("instance", instanceName).
		Str("target", targetPath).
		Msg("unmounting directory")

	cmd := exec.CommandContext(ctx, "multipass", args...)
	_, err = cmd.Output()
	if err != nil {
		logger.Multipass.Load().Error().
			Err(err).
			Str("instance", instanceName).
			Msg("failed to unmount directory")
		return fmt.Errorf("failed to unmount directory: %w", err)
	}

	logger.Multipass.Load().Info().
		Str("instance", instanceName).
		Str("target", targetPath).
		Msg("directory unmounted")
	return nil
}

func (c *multipassClient) UploadFile(instanceName string, localPath string, targetPath string) error {
	if _, err := os.Stat(localPath); os.IsNotExist(err) {
		return fmt.Errorf("local file %q does not exist", localPath)
	} else if err != nil {
		return fmt.Errorf("cannot access local file %q: %w", localPath, err)
	}

	instance, err := c.GetInstance(instanceName)
	if err != nil {
		return fmt.Errorf("failed to get instance: %w", err)
	}
	if instance == nil {
		return fmt.Errorf("instance %q not found", instanceName)
	}
	if instance.State != "Running" {
		return fmt.Errorf("instance %q is not running (current state: %s)", instanceName, instance.State)
	}

	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()

	// Guest paths are POSIX even when the server runs on Windows.
	targetDir := path.Dir(targetPath)
	if targetDir != "." {
		mkdirCmd := exec.CommandContext(ctx, "multipass", "exec", instanceName, "--", "mkdir", "-p", targetDir)
		if err := mkdirCmd.Run(); err != nil {
			return fmt.Errorf("failed to create target directory %q on instance %q: %w", targetDir, instanceName, err)
		}
	}

	// The handler resolves targetPath to an explicit guest file path and we
	// created its parent above, so plain transfer is correct: --parents
	// would recreate leading source directories under the destination.
	args := []string{"transfer", localPath, instanceName + ":" + targetPath}

	logger.Multipass.Load().Info().
		Str("instance", instanceName).
		Str("local", localPath).
		Str("target", targetPath).
		Msg("uploading file to instance")

	cmd := exec.CommandContext(ctx, "multipass", args...)
	var stderrOut string
	_, err = cmd.Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			stderrOut = string(exitErr.Stderr)
			logger.Multipass.Load().Error().
				Err(err).
				Str("instance", instanceName).
				Str("stderr", stderrOut).
				Msg("failed to upload file")
			return fmt.Errorf("failed to upload file: %s", stderrOut)
		}
		logger.Multipass.Load().Error().
			Err(err).
			Str("instance", instanceName).
			Msg("failed to upload file")
		return fmt.Errorf("failed to upload file: %w", err)
	}

	logger.Multipass.Load().Info().
		Str("instance", instanceName).
		Str("target", targetPath).
		Msg("file uploaded to instance")
	return nil
}

func (c *multipassClient) PurgeDeleted() error {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()

	logger.Multipass.Load().Info().Msg("purging deleted instances")
	cmd := exec.CommandContext(ctx, "multipass", "purge")
	_, err := cmd.Output()
	if err != nil {
		logger.Multipass.Load().Error().Err(err).Msg("failed to purge")
		return fmt.Errorf("failed to purge: %w", err)
	}

	c.clearInstanceResourcesCache()
	logger.Multipass.Load().Info().Msg("purged deleted instances")
	return nil
}

func (c *multipassClient) CreateSnapshot(instanceName string, snapshotName string, comment string) error {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout*2)
	defer cancel()

	instance, err := c.GetInstance(instanceName)
	if err != nil {
		return fmt.Errorf("failed to get instance: %w", err)
	}

	wasRunning := instance.State == "Running"

	if wasRunning {
		logger.Multipass.Load().Info().Str("instance", instanceName).Msg("stopping instance for snapshot")
		stopCtx, stopCancel := context.WithTimeout(context.Background(), c.timeout)
		defer stopCancel()

		cmd := exec.CommandContext(stopCtx, "multipass", "stop", instanceName)
		_, err = cmd.Output()
		if err != nil {
			logger.Multipass.Load().Error().Err(err).Str("instance", instanceName).Msg("failed to stop instance for snapshot")
			return fmt.Errorf("failed to stop instance: %w", err)
		}

		for i := 0; i < 10; i++ {
			time.Sleep(500 * time.Millisecond)
			instance, err = c.GetInstance(instanceName)
			if err != nil {
				return fmt.Errorf("failed to get instance state: %w", err)
			}
			if instance.State == "Stopped" {
				break
			}
		}

		if instance.State != "Stopped" {
			return fmt.Errorf("instance did not stop in time, current state: %s", instance.State)
		}
		logger.Multipass.Load().Info().Str("instance", instanceName).Msg("instance stopped, creating snapshot")
	}

	args := []string{"snapshot", instanceName}
	if snapshotName != "" {
		args = append(args, snapshotName)
	}

	logger.Multipass.Load().Info().Str("instance", instanceName).Str("snapshot", snapshotName).Msg("creating snapshot")
	cmd := exec.CommandContext(ctx, "multipass", args...)
	output, err := cmd.Output()
	if err != nil {
		logger.Multipass.Load().Error().Err(err).Str("instance", instanceName).Msg("failed to create snapshot")
		return fmt.Errorf("failed to create snapshot: %w", err)
	}

	if comment != "" {
		setCtx, setCancel := context.WithTimeout(context.Background(), c.timeout)
		defer setCancel()
		setCmd := exec.CommandContext(setCtx, "multipass", "set", fmt.Sprintf("local.%s.%s.comment=%s", instanceName, snapshotName, comment))
		_, setErr := setCmd.Output()
		if setErr != nil {
			logger.Multipass.Load().Warn().Err(setErr).Str("instance", instanceName).Str("snapshot", snapshotName).Msg("failed to set snapshot comment")
		}
	}

	_ = output

	logger.Multipass.Load().Info().Str("instance", instanceName).Str("snapshot", snapshotName).Msg("snapshot created")
	return nil
}

func (c *multipassClient) RestoreSnapshot(instanceName string, snapshotName string) error {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout*2)
	defer cancel()

	args := []string{"restore", instanceName}
	if snapshotName != "" {
		args = append(args, snapshotName)
	}

	logger.Multipass.Load().Info().Str("instance", instanceName).Str("snapshot", snapshotName).Msg("restoring snapshot")
	cmd := exec.CommandContext(ctx, "multipass", args...)
	_, err := cmd.Output()
	if err != nil {
		logger.Multipass.Load().Error().Err(err).Str("instance", instanceName).Msg("failed to restore snapshot")
		return fmt.Errorf("failed to restore snapshot: %w", err)
	}

	logger.Multipass.Load().Info().Str("instance", instanceName).Str("snapshot", snapshotName).Msg("snapshot restored")
	return nil
}

func (c *multipassClient) ListSnapshots(instanceName string) ([]models.Snapshot, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "multipass", "list", "--snapshots", "--format", "json")
	output, err := cmd.Output()
	if err != nil {
		if strings.Contains(err.Error(), "does not exist") {
			return nil, fmt.Errorf("instance %q not found", instanceName)
		}
		return nil, fmt.Errorf("failed to get snapshot list: %w", err)
	}

	var result struct {
		Errors []string `json:"errors"`
		Info   map[string]map[string]struct {
			Comment string `json:"comment"`
			Parent  string `json:"parent"`
		} `json:"info"`
	}

	if err := json.Unmarshal(output, &result); err != nil {
		return nil, fmt.Errorf("failed to parse snapshot list output: %w", err)
	}

	if len(result.Errors) > 0 {
		return nil, fmt.Errorf("multipass error: %s", result.Errors[0])
	}

	instanceSnapshots, ok := result.Info[instanceName]
	if !ok {
		return []models.Snapshot{}, nil
	}

	snapshots := make([]models.Snapshot, 0, len(instanceSnapshots))
	for name, snap := range instanceSnapshots {
		snapshots = append(snapshots, models.Snapshot{
			Name:     name,
			Instance: instanceName,
			Comment:  snap.Comment,
			Parent:   snap.Parent,
		})
	}

	return snapshots, nil
}

func (c *multipassClient) DeleteSnapshot(instanceName string, snapshotName string) error {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()

	logger.Multipass.Load().Info().Str("instance", instanceName).Str("snapshot", snapshotName).Msg("deleting snapshot")
	cmd := exec.CommandContext(ctx, "multipass", "delete", instanceName, "--snapshot", snapshotName)
	_, err := cmd.Output()
	if err != nil {
		logger.Multipass.Load().Error().Err(err).Str("instance", instanceName).Msg("failed to delete snapshot")
		return fmt.Errorf("failed to delete snapshot: %w", err)
	}

	logger.Multipass.Load().Info().Str("instance", instanceName).Str("snapshot", snapshotName).Msg("snapshot deleted")
	return nil
}

func (c *multipassClient) ExportInstance(instanceName string, outputPath string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout*3)
	defer cancel()

	logger.Multipass.Load().Info().Str("instance", instanceName).Str("output", outputPath).Msg("exporting instance")
	instance, err := c.GetInstance(instanceName)
	if err != nil {
		return "", err
	}
	if strings.EqualFold(instance.State, "Deleted") {
		return "", fmt.Errorf("instance %q is deleted; recover it before exporting", instanceName)
	}

	if instance.State != "Stopped" {
		logger.Multipass.Load().Info().Str("instance", instanceName).Msg("stopping instance for export")
		if err := c.StopInstance(instanceName); err != nil {
			return "", fmt.Errorf("instance must be stopped for export: %w", err)
		}
		time.Sleep(2 * time.Second)
	}

	if outputPath == "" {
		outputPath = fmt.Sprintf("./%s.img", instanceName)
	}

	cmd := exec.CommandContext(ctx, "multipass", "export", instanceName, outputPath)
	_, err = cmd.Output()
	if err != nil {
		logger.Multipass.Load().Error().Err(err).Str("instance", instanceName).Msg("failed to export instance")
		return "", fmt.Errorf("failed to export instance: %w", err)
	}

	logger.Multipass.Load().Info().Str("instance", instanceName).Str("output", outputPath).Msg("instance exported")
	return outputPath, nil
}

func (c *multipassClient) ImportInstance(imagePath string, name string, cpus int, memory string, disk string) (*models.Instance, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout*3)
	defer cancel()

	args := []string{"launch"}

	if name != "" {
		args = append(args, "-n", name)
	}
	if cpus > 0 {
		args = append(args, "-c", fmt.Sprintf("%d", cpus))
	}
	if memory != "" {
		args = append(args, "-m", memory)
	}
	if disk != "" {
		args = append(args, "-d", disk)
	}

	args = append(args, imagePath)

	logger.Multipass.Load().Info().Str("image", imagePath).Str("name", name).Msg("importing instance")
	cmd := exec.CommandContext(ctx, "multipass", args...)
	output, err := cmd.Output()
	if err != nil {
		logger.Multipass.Load().Error().Err(err).Str("image", imagePath).Msg("failed to import instance")
		return nil, fmt.Errorf("failed to import instance: %w", err)
	}

	outputStr := string(output)
	if strings.Contains(outputStr, "Launched:") {
		parts := strings.Split(outputStr, ":")
		if len(parts) >= 2 {
			instanceName := strings.TrimSpace(parts[1])
			logger.Multipass.Load().Info().Str("name", instanceName).Msg("instance imported")
			return c.GetInstance(instanceName)
		}
	}

	return c.GetInstance(name)
}

func (c *multipassClient) GetHostInfo() (*models.HostInfo, error) {
	const (
		cpuReserved    int64 = 2
		memoryReserved int64 = 2 * 1024 * 1024 * 1024
	)

	var cpuCores int64
	var memoryBytes int64
	var diskBytes int64

	switch runtime.GOOS {
	case "windows":
		cmd := exec.Command("powershell", "-Command", "(Get-CimInstance Win32_Processor).NumberOfLogicalProcessors")
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("failed to get CPU count: %w", err)
		}
		n, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("failed to parse CPU count: %w", err)
		}
		cpuCores = n

		cmd = exec.Command("powershell", "-Command", "(Get-CimInstance Win32_OperatingSystem).TotalVisibleMemorySize * 1024")
		out, err = cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("failed to get memory: %w", err)
		}
		n, err = strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("failed to parse memory: %w", err)
		}
		memoryBytes = n

		cmd = exec.Command("powershell", "-Command", "(Get-PSDrive C).Free")
		out, err = cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("failed to get disk space: %w", err)
		}
		n, err = strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("failed to parse disk space: %w", err)
		}
		diskBytes = n

	case "darwin":
		cmd := exec.Command("sysctl", "-n", "hw.ncpu")
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("failed to get CPU count: %w", err)
		}
		n, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("failed to parse CPU count: %w", err)
		}
		cpuCores = n

		cmd = exec.Command("sysctl", "-n", "hw.memsize")
		out, err = cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("failed to get memory: %w", err)
		}
		n, err = strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("failed to parse memory: %w", err)
		}
		memoryBytes = n

		dataDir := multipassDataDir()
		cmd = exec.Command("df", "-B1", dataDir)
		out, err = cmd.Output()
		if err != nil {
			// Fallback to root if data directory doesn't exist yet
			cmd = exec.Command("df", "-B1", "/")
			out, err = cmd.Output()
			if err != nil {
				return nil, fmt.Errorf("failed to get disk space: %w", err)
			}
		}
		lines := strings.Split(string(out), "\n")
		if len(lines) >= 2 {
			fields := strings.Fields(lines[1])
			if len(fields) >= 4 {
				n, err = strconv.ParseInt(fields[3], 10, 64)
				if err != nil {
					return nil, fmt.Errorf("failed to parse disk space: %w", err)
				}
				diskBytes = n
			}
		}

	case "linux":
		cmd := exec.Command("nproc")
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("failed to get CPU count: %w", err)
		}
		n, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("failed to parse CPU count: %w", err)
		}
		cpuCores = n

		cmd = exec.Command("free", "-b")
		out, err = cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("failed to get memory: %w", err)
		}
		lines := strings.Split(string(out), "\n")
		for _, line := range lines {
			fields := strings.Fields(line)
			if len(fields) >= 2 && fields[0] == "Mem:" {
				n, err = strconv.ParseInt(fields[1], 10, 64)
				if err != nil {
					return nil, fmt.Errorf("failed to parse memory: %w", err)
				}
				memoryBytes = n
				break
			}
		}

		cmd = exec.Command("df", "-B1", "/")
		out, err = cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("failed to get disk space: %w", err)
		}
		lines = strings.Split(string(out), "\n")
		if len(lines) >= 2 {
			fields := strings.Fields(lines[1])
			if len(fields) >= 4 {
				n, err = strconv.ParseInt(fields[3], 10, 64)
				if err != nil {
					return nil, fmt.Errorf("failed to parse disk space: %w", err)
				}
				diskBytes = n
			}
		}

	default:
		return nil, fmt.Errorf("unsupported platform: %s", runtime.GOOS)
	}

	cpuAvailable := cpuCores - cpuReserved
	if cpuAvailable < 1 {
		cpuAvailable = 1
	}

	memoryAvailable := memoryBytes - memoryReserved
	if memoryAvailable < 512*1024*1024 {
		memoryAvailable = 512 * 1024 * 1024
	}

	return &models.HostInfo{
		CPUCores:        cpuCores,
		CPUAvailable:    cpuAvailable,
		CPUReserved:     cpuReserved,
		MemoryBytes:     memoryBytes,
		MemoryAvailable: memoryAvailable,
		MemoryReserved:  memoryReserved,
		DiskBytes:       diskBytes,
		DiskAvailable:   diskBytes,
	}, nil
}

func (c *multipassClient) SetInstanceResources(name string, cpus int, memory string, disk string) error {
	instance, err := c.GetInstance(name)
	if err != nil {
		return fmt.Errorf("failed to get instance: %w", err)
	}

	if instance.State != "Stopped" {
		return fmt.Errorf("instance must be stopped to modify resources (current state: %s)", instance.State)
	}

	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()

	if cpus > 0 && cpus != instance.CPU {
		logger.Multipass.Load().Info().Str("name", name).Int("cpus", cpus).Int("current", instance.CPU).Msg("setting CPU")
		cmd := exec.CommandContext(ctx, "multipass", "set", fmt.Sprintf("local.%s.cpus=%d", name, cpus))
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("failed to set CPU to %d: %w (output: %s)", cpus, err, strings.TrimSpace(string(out)))
		}
	}

	if memory != "" && memory != instance.Memory {
		logger.Multipass.Load().Info().Str("name", name).Str("memory", memory).Str("current", instance.Memory).Msg("setting memory")
		cmd := exec.CommandContext(ctx, "multipass", "set", fmt.Sprintf("local.%s.memory=%s", name, memory))
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("failed to set memory to %s: %w (output: %s)", memory, err, strings.TrimSpace(string(out)))
		}
	}

	if disk != "" && disk != instance.Disk {
		logger.Multipass.Load().Info().Str("name", name).Str("disk", disk).Str("current", instance.Disk).Msg("setting disk")
		cmd := exec.CommandContext(ctx, "multipass", "set", fmt.Sprintf("local.%s.disk=%s", name, disk))
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("failed to set disk to %s: %w (output: %s)", disk, err, strings.TrimSpace(string(out)))
		}
	}

	c.invalidateInstanceResources(name)
	logger.Multipass.Load().Info().Str("name", name).Msg("instance resources updated")
	return nil
}

func multipassDataDir() string {
	// Snap installs use this path
	snapPath := "/var/snap/multipass/common/data/multipassd/vault/instances/"
	if _, err := os.Stat(snapPath); err == nil {
		return snapPath
	}

	// Non-snap Linux installs use the user's home directory
	homeDir, err := os.UserHomeDir()
	if err == nil {
		localPath := filepath.Join(homeDir, ".local", "share", "multipass")
		if _, err := os.Stat(localPath); err == nil {
			return localPath
		}
	}

	// macOS installs
	if runtime.GOOS == "darwin" && homeDir != "" {
		macPaths := []string{
			"/var/root/Library/Application Support/multipassd/",
			filepath.Join(homeDir, "Library", "Application Support", "multipassd"),
		}
		for _, p := range macPaths {
			if _, err := os.Stat(p); err == nil {
				return p
			}
		}
	}

	// Fallback to root if neither exists
	return "/"
}

func parseCPU(cpuStr string) int {
	if cpuStr == "" {
		return 0
	}
	n, err := strconv.Atoi(cpuStr)
	if err != nil {
		return 0
	}
	return n
}

func parseBytes(s string) uint64 {
	if s == "" {
		return 0
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

func formatBytes(n uint64) string {
	if n == 0 {
		return "0 B"
	}
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := uint64(unit), 0
	for n >= div*unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}
