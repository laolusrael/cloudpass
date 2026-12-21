package multipass

import (
	"os/exec"
	"testing"
	"time"

	"cloudpass/internal/models"

	"github.com/stretchr/testify/assert"
)

func multipassAvailable() bool {
	_, err := exec.LookPath("multipass")
	return err == nil
}

func TestGetInstanceResources_Success(t *testing.T) {
	if !multipassAvailable() {
		t.Skip("multipass not available")
	}
	client := &multipassClient{timeout: 30 * time.Second}

	resources, err := client.GetInstanceResources("test-vm")

	assert.NoError(t, err)
	assert.NotNil(t, resources)
}

func TestGetInstanceResources_NotFound(t *testing.T) {
	if !multipassAvailable() {
		t.Skip("multipass not available")
	}
	client := &multipassClient{timeout: 30 * time.Second}

	resources, err := client.GetInstanceResources("nonexistent-vm")

	assert.Error(t, err)
	assert.NotNil(t, resources)
}

func TestMockClient_GetInstanceResources(t *testing.T) {
	mockClient := NewMockClient()
	mockClient.SetInstances([]models.Instance{
		{Name: "test-vm", CPU: 4, Memory: "4G", Disk: "20G"},
	})

	resources, err := mockClient.GetInstanceResources("test-vm")

	assert.NoError(t, err)
	assert.NotNil(t, resources)
	assert.Equal(t, 4, resources.CPUs)
	assert.Equal(t, "4G", resources.Memory)
	assert.Equal(t, "20G", resources.Disk)
}

func TestMockClient_GetInstanceResources_NotFound(t *testing.T) {
	mockClient := NewMockClient()
	mockClient.SetInstances([]models.Instance{
		{Name: "other-vm", CPU: 2, Memory: "2G", Disk: "10G"},
	})

	resources, err := mockClient.GetInstanceResources("nonexistent")

	assert.Error(t, err)
	assert.Nil(t, resources)
	assert.Contains(t, err.Error(), "not found")
}

func TestInstanceIsReady(t *testing.T) {
	cases := []struct {
		name     string
		instance *models.Instance
		want     bool
	}{
		{"nil", nil, false},
		{"starting with no ip", &models.Instance{Name: "vm", State: "Starting"}, false},
		{"running without ip", &models.Instance{Name: "vm", State: "Running"}, false},
		{"running with ip", &models.Instance{Name: "vm", State: "Running", IPv4: []string{"10.0.0.2"}}, true},
		{"stopped with ip", &models.Instance{Name: "vm", State: "Stopped", IPv4: []string{"10.0.0.2"}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, instanceIsReady(tc.instance))
		})
	}
}

func TestGetInstanceResources_UsesCacheAndInvalidates(t *testing.T) {
	client := &multipassClient{
		timeout: time.Second,
		resourceCache: map[string]resourceCacheEntry{
			"test-vm": {
				resources: &models.InstanceResources{CPUs: 2, Memory: "2G", Disk: "10G"},
				expires:   time.Now().Add(time.Minute),
			},
		},
	}

	resources, err := client.GetInstanceResources("test-vm")
	assert.NoError(t, err)
	assert.Equal(t, 2, resources.CPUs)
	assert.Equal(t, "2G", resources.Memory)
	assert.Equal(t, "10G", resources.Disk)

	// Returned copy must not alias the cache entry.
	resources.CPUs = 99
	cached, err := client.GetInstanceResources("test-vm")
	assert.NoError(t, err)
	assert.Equal(t, 2, cached.CPUs)

	client.invalidateInstanceResources("test-vm")
	client.resourceMu.Lock()
	_, cachedStillPresent := client.resourceCache["test-vm"]
	client.resourceMu.Unlock()
	assert.False(t, cachedStillPresent)
}

func TestGetInstanceResources_IgnoresExpiredCache(t *testing.T) {
	client := &multipassClient{
		timeout: time.Second,
		resourceCache: map[string]resourceCacheEntry{
			"test-vm": {
				resources: &models.InstanceResources{CPUs: 2, Memory: "2G", Disk: "10G"},
				expires:   time.Now().Add(-time.Minute),
			},
		},
	}
	if multipassAvailable() {
		t.Skip("real multipass installed; expired cache falls through to CLI")
	}
	resources, err := client.GetInstanceResources("test-vm")
	assert.Error(t, err)
	assert.Equal(t, 0, resources.CPUs)
}
