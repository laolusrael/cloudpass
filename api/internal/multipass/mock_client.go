package multipass

import (
	"fmt"
	"strings"
	"time"

	"cloudpass/internal/models"
)

type MockClient struct {
	instances        []models.Instance
	images           []models.Image
	networks         []models.Network
	getInstanceErr   error
	listImagesErr    error
	listNetworksErr  error
	createNetworkErr error
	deleteNetworkErr error
	suspendErr       error
	resumeErr        error
	recoverErr       error
	uploadErr        error
	lastUploadLocal  string
	lastUploadTarget string
	mountErr         error
	unmountErr       error
	allInfoErr       error
	lastMountSource  string
	lastMountTarget  string
	lastMountOpts    MountOptions
	lastImportPath   string
	launchStartErr   error
	launchExitErr    error
}

func (m *MockClient) SetListImagesErr(err error) {
	m.listImagesErr = err
}

func NewMockClient() *MockClient {
	return &MockClient{
		instances: []models.Instance{},
		images:    []models.Image{},
		networks:  []models.Network{},
	}
}

func (m *MockClient) ListInstances() ([]models.Instance, error) {
	return m.instances, nil
}

func (m *MockClient) GetInstance(name string) (*models.Instance, error) {
	if m.getInstanceErr != nil {
		return nil, m.getInstanceErr
	}
	for _, inst := range m.instances {
		if inst.Name == name {
			return &inst, nil
		}
	}
	return nil, fmt.Errorf("instance %q not found", name)
}

func (m *MockClient) GetInstanceResources(name string) (*models.InstanceResources, error) {
	for _, inst := range m.instances {
		if inst.Name == name {
			return &models.InstanceResources{
				CPUs:   inst.CPU,
				Memory: inst.Memory,
				Disk:   inst.Disk,
			}, nil
		}
	}
	return nil, fmt.Errorf("instance %q not found", name)
}

func (m *MockClient) GetInstanceIP(name string) (string, error) {
	inst, err := m.GetInstance(name)
	if err != nil {
		return "", err
	}
	if inst == nil {
		return "", fmt.Errorf("instance %q not found", name)
	}
	if len(inst.IPv4) == 0 {
		return "", fmt.Errorf("instance has no IPv4 address")
	}
	return inst.IPv4[0], nil
}

func (m *MockClient) CreateInstance(opts models.CreateInstanceRequest) (*models.Instance, error) {
	inst := models.Instance{Name: opts.Name}
	m.instances = append(m.instances, inst)
	return &inst, nil
}

func (m *MockClient) LaunchInstanceBackground(opts models.CreateInstanceRequest) (<-chan error, error) {
	if m.launchStartErr != nil {
		return nil, m.launchStartErr
	}
	if m.launchExitErr != nil {
		done := make(chan error, 1)
		done <- m.launchExitErr
		return done, nil
	}
	inst := models.Instance{Name: opts.Name, State: "Running"}
	m.instances = append(m.instances, inst)
	return nil, nil
}

func (m *MockClient) WaitForInstance(name string, timeout time.Duration, launchDone <-chan error) (*models.Instance, error) {
	if launchDone != nil {
		select {
		case err, ok := <-launchDone:
			if ok && err != nil {
				for _, inst := range m.instances {
					if inst.Name == name {
						return &inst, nil
					}
				}
				return nil, err
			}
		default:
		}
	}
	for _, inst := range m.instances {
		if inst.Name == name {
			return &inst, nil
		}
	}
	return nil, fmt.Errorf("instance %q not found", name)
}

func (m *MockClient) StartInstance(name string) error {
	return nil
}

func (m *MockClient) StopInstance(name string) error {
	return nil
}

func (m *MockClient) RestartInstance(name string) error {
	return nil
}

func (m *MockClient) SuspendInstance(name string) error {
	if m.suspendErr != nil {
		return m.suspendErr
	}
	return nil
}

func (m *MockClient) ResumeInstance(name string) error {
	if m.resumeErr != nil {
		return m.resumeErr
	}
	return nil
}

func (m *MockClient) DeleteInstance(name string) error {
	return nil
}

func (m *MockClient) RecoverInstance(name string) error {
	if m.recoverErr != nil {
		return m.recoverErr
	}
	for i := range m.instances {
		if m.instances[i].Name == name {
			m.instances[i].State = "Stopped"
			return nil
		}
	}
	return fmt.Errorf("instance %q not found", name)
}

func (m *MockClient) ListImages() ([]models.Image, error) {
	if m.listImagesErr != nil {
		return nil, m.listImagesErr
	}
	return m.images, nil
}

func (m *MockClient) ListNetworks() ([]models.Network, error) {
	if m.listNetworksErr != nil {
		return nil, m.listNetworksErr
	}
	return m.networks, nil
}

func (m *MockClient) CreateNetwork(name string, mode string, mac string) error {
	if m.createNetworkErr != nil {
		return m.createNetworkErr
	}
	m.networks = append(m.networks, models.Network{Name: name})
	return nil
}

func (m *MockClient) DeleteNetwork(name string) error {
	if m.deleteNetworkErr != nil {
		return m.deleteNetworkErr
	}
	return nil
}

func (m *MockClient) SetInstances(instances []models.Instance) {
	m.instances = instances
}

func (m *MockClient) SetImages(images []models.Image) {
	m.images = images
}

func (m *MockClient) SetNetworks(networks []models.Network) {
	m.networks = networks
}

func (m *MockClient) SetGetInstanceErr(err error) {
	m.getInstanceErr = err
}

func (m *MockClient) SetLaunchStartErr(err error) {
	m.launchStartErr = err
}

func (m *MockClient) SetLaunchExitErr(err error) {
	m.launchExitErr = err
}

func (m *MockClient) SetSuspendErr(err error) {
	m.suspendErr = err
}

func (m *MockClient) SetRecoverErr(err error) {
	m.recoverErr = err
}

func (m *MockClient) SetUploadErr(err error) {
	m.uploadErr = err
}

func (m *MockClient) SetMountErr(err error) {
	m.mountErr = err
}

func (m *MockClient) SetUnmountErr(err error) {
	m.unmountErr = err
}

func (m *MockClient) LastMount() (sourcePath string, targetPath string, opts MountOptions) {
	return m.lastMountSource, m.lastMountTarget, m.lastMountOpts
}

func (m *MockClient) LastUpload() (localPath string, targetPath string) {
	return m.lastUploadLocal, m.lastUploadTarget
}

func (m *MockClient) SetResumeErr(err error) {
	m.resumeErr = err
}

func (m *MockClient) SetCreateNetworkErr(err error) {
	m.createNetworkErr = err
}

func (m *MockClient) SetDeleteNetworkErr(err error) {
	m.deleteNetworkErr = err
}

func (m *MockClient) SetListNetworksErr(err error) {
	m.listNetworksErr = err
}

func (m *MockClient) GetAllInstancesInfo() ([]models.Instance, error) {
	if m.allInfoErr != nil {
		return nil, m.allInfoErr
	}
	return m.instances, nil
}

func (m *MockClient) SetAllInstancesInfoErr(err error) {
	m.allInfoErr = err
}

func (m *MockClient) MountInstance(instanceName string, sourcePath string, targetPath string, opts MountOptions) error {
	if m.mountErr != nil {
		return m.mountErr
	}
	// Mirror the real client: unknown instances and non-running instances
	// fail so handler error mapping stays covered by tests.
	inst, err := m.GetInstance(instanceName)
	if err != nil {
		return err
	}
	if inst.State != "Running" {
		return fmt.Errorf("instance %q is not running (current state: %s)", instanceName, inst.State)
	}
	m.lastMountSource = sourcePath
	m.lastMountTarget = targetPath
	m.lastMountOpts = opts
	return nil
}

func (m *MockClient) UnmountInstance(instanceName string, targetPath string) error {
	if m.unmountErr != nil {
		return m.unmountErr
	}
	if _, err := m.GetInstance(instanceName); err != nil {
		return err
	}
	return nil
}

func (m *MockClient) ensureTargetPath(instanceName string, targetPath string) error {
	return nil
}

func (m *MockClient) UploadFile(instanceName string, localPath string, targetPath string) error {
	if m.uploadErr != nil {
		return m.uploadErr
	}
	// Mirror the real client: unknown instances and non-running instances
	// fail so handler error mapping stays covered by tests.
	inst, err := m.GetInstance(instanceName)
	if err != nil {
		return err
	}
	if inst.State != "Running" {
		return fmt.Errorf("instance %q is not running (current state: %s)", instanceName, inst.State)
	}
	m.lastUploadLocal = localPath
	m.lastUploadTarget = targetPath
	return nil
}

func (m *MockClient) PurgeDeleted() error {
	return nil
}

func (m *MockClient) CreateSnapshot(instanceName string, snapshotName string, comment string) error {
	return nil
}

func (m *MockClient) RestoreSnapshot(instanceName string, snapshotName string) error {
	return nil
}

func (m *MockClient) ListSnapshots(instanceName string) ([]models.Snapshot, error) {
	return []models.Snapshot{
		{
			Name:      "snap1",
			Instance:  instanceName,
			CreatedAt: "2024-01-01T00:00:00Z",
		},
	}, nil
}

func (m *MockClient) DeleteSnapshot(instanceName string, snapshotName string) error {
	return nil
}

func (m *MockClient) ExportInstance(instanceName string, outputPath string) (string, error) {
	for _, inst := range m.instances {
		if inst.Name == instanceName && strings.EqualFold(inst.State, "Deleted") {
			return "", fmt.Errorf("instance %q is deleted; recover it before exporting", instanceName)
		}
	}
	if outputPath == "" {
		outputPath = "./" + instanceName + ".img"
	}
	return outputPath, nil
}

func (m *MockClient) ImportInstance(imagePath string, name string, cpus int, memory string, disk string) (*models.Instance, error) {
	m.lastImportPath = imagePath
	inst := models.Instance{Name: name}
	m.instances = append(m.instances, inst)
	return &inst, nil
}

func (m *MockClient) LastImportPath() string {
	return m.lastImportPath
}

func (m *MockClient) Authenticate(passphrase string) error {
	return nil
}

func (m *MockClient) GetHostInfo() (*models.HostInfo, error) {
	return &models.HostInfo{
		CPUCores:        8,
		CPUAvailable:    6,
		CPUReserved:     2,
		MemoryBytes:     16 * 1024 * 1024 * 1024,
		MemoryAvailable: 14 * 1024 * 1024 * 1024,
		MemoryReserved:  2 * 1024 * 1024 * 1024,
		DiskBytes:       500 * 1024 * 1024 * 1024,
		DiskAvailable:   500 * 1024 * 1024 * 1024,
	}, nil
}

func (m *MockClient) SetInstanceResources(name string, cpus int, memory string, disk string) error {
	for i, inst := range m.instances {
		if inst.Name == name {
			if cpus > 0 {
				m.instances[i].CPU = cpus
			}
			if memory != "" {
				m.instances[i].Memory = memory
			}
			if disk != "" {
				m.instances[i].Disk = disk
			}
			return nil
		}
	}
	return fmt.Errorf("instance %q not found", name)
}

func (m *MockClient) SetTimeout(_ int) {}
