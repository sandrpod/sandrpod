// Copyright 2026 SandrPod Contributors
// Alibaba Cloud provider implementation

package aliyun

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	aliyunerrors "github.com/aliyun/alibaba-cloud-sdk-go/sdk/errors"
	"github.com/aliyun/alibaba-cloud-sdk-go/sdk/requests"
	"github.com/aliyun/alibaba-cloud-sdk-go/services/ecs"

	"github.com/sandrpod/sandrpod/pkg/provider"
)

// AliyunProvider is the Alibaba Cloud implementation of the Provider interface.
type AliyunProvider struct {
	region     string
	accessKey  string
	secretKey  string
	ecsClient  *ecs.Client
	mu         sync.RWMutex
	vms        map[string]*provider.VMInfo
	imageCache map[string]string
}

// Config holds Alibaba Cloud credentials and region settings.
type Config struct {
	Region    string // Region, e.g. "cn-hangzhou"
	AccessKey string // Access Key ID
	SecretKey string // Access Key Secret
}

// NewAliyunProvider creates an Alibaba Cloud provider from the given configuration.
func NewAliyunProvider(cfg *Config) (*AliyunProvider, error) {
	client, err := ecs.NewClientWithAccessKey(cfg.Region, cfg.AccessKey, cfg.SecretKey)
	if err != nil {
		return nil, fmt.Errorf("failed to create ECS client: %w", err)
	}

	return &AliyunProvider{
		region:     cfg.Region,
		accessKey:  cfg.AccessKey,
		secretKey:  cfg.SecretKey,
		ecsClient:  client,
		vms:        make(map[string]*provider.VMInfo),
		imageCache: make(map[string]string),
	}, nil
}

// instanceIDsJSON builds the JSON-array string Aliyun's DescribeInstances
// InstanceIds field expects. Marshaling (vs fmt.Sprintf(`["%s"]`, id)) escapes
// the id, so an id containing `","` can't widen the array to query another
// instance in the same account/region.
func instanceIDsJSON(id string) string {
	b, err := json.Marshal([]string{id})
	if err != nil { // string slice never fails to marshal
		return `[]`
	}
	return string(b)
}

// checkRegion refuses a request whose region is not the one this provider's
// clients are bound to. Every other call (describe, delete, execute, list)
// defaults to the client's region, so an instance created somewhere else was
// invisible to all of them — it could not be health-checked, connected to, or
// even terminated, and the cloud sweep never saw it.
func (p *AliyunProvider) checkRegion(region string) error {
	if region == "" || p.region == "" || region == p.region {
		return nil
	}
	return fmt.Errorf("provider \"aliyun\" is configured for region %q but the request names %q: "+
		"one provider instance serves one region (set ALIYUN_REGION, or run another control plane per region)",
		p.region, region)
}

// newClientToken makes RunInstances idempotent for the SDK's own transport
// retries: a request that succeeded but whose response was lost would
// otherwise come back as a second, billable instance.
func newClientToken() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("sandrpod-%d", time.Now().UnixNano())
	}
	return "sandrpod-" + hex.EncodeToString(b[:])
}

func (p *AliyunProvider) Name() string {
	return "aliyun"
}

func (p *AliyunProvider) DisplayName() string {
	return "Alibaba Cloud"
}

// mapInstanceState maps an Alibaba Cloud ECS instance status string to VMState.
func mapInstanceState(ecsState string) provider.VMState {
	switch ecsState {
	case "Running":
		return provider.VMStateRunning
	case "Starting":
		return provider.VMStatePending
	case "Stopping":
		return provider.VMStateStopping
	case "Stopped":
		return provider.VMStateStopped
	default:
		return provider.VMStatePending
	}
}

// mapEcsInstanceToVM maps an ECS instance to a VMInfo struct.
func mapEcsInstanceToVM(instance ecs.Instance) *provider.VMInfo {
	publicIP := ""
	if len(instance.PublicIpAddress.IpAddress) > 0 {
		publicIP = instance.PublicIpAddress.IpAddress[0]
	}

	privateIP := ""
	if len(instance.InnerIpAddress.IpAddress) > 0 {
		privateIP = instance.InnerIpAddress.IpAddress[0]
	}

	// CreationTime is an RFC3339 timestamp (e.g. "2024-01-02T03:04:05Z"). Leave
	// CreatedAt zero if it's missing or malformed rather than failing the
	// whole mapping.
	createdAt := time.Time{}
	if instance.CreationTime != "" {
		if t, err := time.Parse(time.RFC3339, instance.CreationTime); err == nil {
			createdAt = t
		}
	}

	return &provider.VMInfo{
		ID:           instance.InstanceId,
		Name:         instance.InstanceName,
		Region:       instance.RegionId,
		InstanceType: instance.InstanceType,
		State:        mapInstanceState(instance.Status),
		PublicIP:     publicIP,
		PrivateIP:    privateIP,
		CreatedAt:    createdAt,
	}
}

// createVMIPPollInterval/Timeout bound how long CreateVM waits for
// DescribeInstances to report an assigned public IP after StartInstance.
const (
	createVMIPPollInterval = 5 * time.Second
	createVMIPPollTimeout  = 90 * time.Second
)

// CreateVM creates an ECS instance on Alibaba Cloud.
func (p *AliyunProvider) CreateVM(ctx context.Context, req *provider.CreateVMRequest) (*provider.VMInfo, error) {
	if err := p.checkRegion(req.Region); err != nil {
		return nil, err
	}
	region := req.Region
	if region == "" {
		region = p.region
	}

	// Resolve image ID. Fail loudly rather than silently falling back to a
	// hard-coded, region-specific image ID that may not exist or be stale.
	imageID := req.ImageID
	if imageID == "" {
		resolved, err := p.GetDefaultImage(ctx, region)
		if err != nil {
			return nil, fmt.Errorf("no image specified and default image lookup failed: %w", err)
		}
		imageID = resolved
	}

	// RunInstances both creates and auto-starts the instance in a single call.
	// The older CreateInstance leaves the instance Stopped, and a separate
	// StartInstance races its initialization (IncorrectInstanceStatus), so we
	// mirror the AWS provider's RunInstances flow here.
	runReq := ecs.CreateRunInstancesRequest()
	runReq.RegionId = region
	runReq.ImageId = imageID
	runReq.InstanceType = req.InstanceType
	runReq.InstanceName = req.Name
	runReq.Amount = requests.NewInteger(1)

	tags := runInstanceTags(req.Tags)
	runReq.Tag = &tags

	// Security group
	if req.NetworkConfig != nil && req.NetworkConfig.SecurityGroup != "" {
		runReq.SecurityGroupId = req.NetworkConfig.SecurityGroup
	}

	// VSwitch (subnet). The scheduler only ever populates SubnetID (never
	// VpcID), so gating this on VpcID being set meant VSwitchId was never
	// applied and instances landed in a default/random vswitch.
	if req.NetworkConfig != nil && req.NetworkConfig.SubnetID != "" {
		runReq.VSwitchId = req.NetworkConfig.SubnetID
	}

	// Public IP
	if req.NetworkConfig != nil && req.NetworkConfig.PublicIP {
		runReq.InternetMaxBandwidthOut = requests.NewInteger(10) // 10 Mbps
	}

	applySpot(req, runReq)

	// Idempotency for the SDK's transport retries (see newClientToken).
	runReq.ClientToken = newClientToken()

	// Disk configuration
	if req.DiskConfig != nil && req.DiskConfig.SizeGiB > 0 {
		runReq.SystemDiskSize = strconv.Itoa(req.DiskConfig.SizeGiB)
		runReq.SystemDiskCategory = req.DiskConfig.VolumeType
	}

	resp, err := p.ecsClient.RunInstances(runReq)
	if err != nil {
		return nil, fmt.Errorf("failed to run instance (image=%s type=%s vswitch=%s): %w",
			imageID, runReq.InstanceType, runReq.VSwitchId, err)
	}
	if len(resp.InstanceIdSets.InstanceIdSet) == 0 {
		return nil, fmt.Errorf("RunInstances returned no instance id")
	}
	instanceID := resp.InstanceIdSets.InstanceIdSet[0]

	// Build a baseline VMInfo in case the IP-polling below never observes a
	// ready instance — callers (the scheduler) still get a usable record.
	vmInfo := &provider.VMInfo{
		ID:           instanceID,
		Name:         req.Name,
		Region:       region,
		InstanceType: req.InstanceType,
		State:        provider.VMStatePending,
	}

	// Poll DescribeInstances until the instance is Running and/or has a
	// public IP assigned, or the bounded timeout/context expires. The
	// scheduler uses vm.PublicIP to bootstrap Poder over SSH, so returning
	// before the IP is assigned would leave it with nothing to connect to.
	needPublicIP := req.NetworkConfig == nil || req.NetworkConfig.PublicIP
	if vm, ok := p.pollForRunningVM(ctx, instanceID, needPublicIP); ok {
		vmInfo = vm
		if vmInfo.Name == "" {
			vmInfo.Name = req.Name
		}
	}

	p.mu.Lock()
	p.vms[instanceID] = vmInfo
	p.mu.Unlock()

	return vmInfo, nil
}

// runInstanceTags builds the launch tags. A duplicate key in the request's tags
// makes the API reject the create, so the ownership tag cannot be redefined.
func runInstanceTags(extra map[string]string) []ecs.RunInstancesTag {
	tags := []ecs.RunInstancesTag{{Key: "sandrpod", Value: "true"}}
	for k, v := range extra {
		if k == "" || k == "sandrpod" {
			continue
		}
		tags = append(tags, ecs.RunInstancesTag{Key: k, Value: v})
	}
	return tags
}

// pollForRunningVM polls DescribeInstances for up to createVMIPPollTimeout,
// returning the most recently observed VMInfo once the instance is Running and,
// when the create asked for one, has a public IP. Requiring both matters: the
// state can flip to Running a few seconds before the address appears, and
// returning then handed the scheduler an empty PublicIP that it treats as a
// failed create and destroys the machine over. The bool return reports whether
// a successful describe was ever made (so callers can fall back to a baseline
// VMInfo).
func (p *AliyunProvider) pollForRunningVM(ctx context.Context, instanceID string, needPublicIP bool) (*provider.VMInfo, bool) {
	pollCtx, cancel := context.WithTimeout(ctx, createVMIPPollTimeout)
	defer cancel()

	ticker := time.NewTicker(createVMIPPollInterval)
	defer ticker.Stop()

	var lastSeen *provider.VMInfo
	for {
		req := ecs.CreateDescribeInstancesRequest()
		req.InstanceIds = instanceIDsJSON(instanceID)
		if resp, err := p.ecsClient.DescribeInstances(req); err == nil && len(resp.Instances.Instance) > 0 {
			vm := mapEcsInstanceToVM(resp.Instances.Instance[0])
			lastSeen = vm
			if vm.State == provider.VMStateRunning && (!needPublicIP || vm.PublicIP != "") {
				return vm, true
			}
		}

		select {
		case <-pollCtx.Done():
			return lastSeen, lastSeen != nil
		case <-ticker.C:
		}
	}
}

// DeleteVM terminates and removes the specified ECS instance.
func (p *AliyunProvider) DeleteVM(ctx context.Context, vmID string) error {
	req := ecs.CreateDeleteInstanceRequest()
	req.RegionId = p.region
	req.InstanceId = vmID
	req.Force = "true" // Force delete even if running

	// A machine that is still starting refuses deletion
	// (IncorrectInstanceStatus.Initializing), and that is precisely when cleanup
	// runs: the create failed seconds after RunInstances. Retrying for a minute is
	// the difference between "terminated" and a billable orphan the caller has to
	// find by hand — which is what happened on the first real provisioning run.
	deadline := time.Now().Add(90 * time.Second)
	var lastErr error
	for {
		if _, err := p.ecsClient.DeleteInstance(req); err == nil || isNotFound(err) {
			// Already gone is the outcome the caller wanted; reporting it as a
			// failure made orphan cleanup say "terminate it by hand" about a
			// machine that no longer exists.
			lastErr = nil
			break
		} else {
			lastErr = err
			if !strings.Contains(err.Error(), "IncorrectInstanceStatus") || time.Now().After(deadline) {
				break
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("failed to delete instance: %w", ctx.Err())
		case <-time.After(5 * time.Second):
		}
	}
	if lastErr != nil {
		// Stop it hard and try once more: a stuck Initializing state clears when the
		// instance is explicitly stopped.
		stop := ecs.CreateStopInstanceRequest()
		stop.InstanceId = vmID
		stop.ForceStop = "true"
		if _, serr := p.ecsClient.StopInstance(stop); serr == nil {
			for i := 0; i < 6; i++ {
				if _, err := p.ecsClient.DeleteInstance(req); err == nil || isNotFound(err) {
					lastErr = nil
					break
				}
				select {
				case <-ctx.Done():
					return fmt.Errorf("failed to delete instance: %w", ctx.Err())
				case <-time.After(5 * time.Second):
				}
			}
		}
	}
	if lastErr != nil {
		return fmt.Errorf("failed to delete instance: %w", lastErr)
	}

	p.mu.Lock()
	delete(p.vms, vmID)
	p.mu.Unlock()

	return nil
}

// applySpot turns a request for preemptible capacity into RunInstances fields.
// Split out so the mapping is testable without an ECS client: SpotAsPriceGo is
// the only strategy that reliably yields an instance, and SpotDuration=0 is the
// "no guaranteed duration" mode — a duration makes the price behave like an
// on-demand reservation.
func applySpot(req *provider.CreateVMRequest, runReq *ecs.RunInstancesRequest) {
	if req.Spot {
		runReq.SpotStrategy = "SpotAsPriceGo"
		runReq.SpotDuration = requests.NewInteger(0)
		if req.SpotPriceLimit > 0 {
			runReq.SpotStrategy = "SpotWithPriceLimit"
			runReq.SpotPriceLimit = requests.NewFloat(req.SpotPriceLimit)
		}
	}
}

// GetVM retrieves information about a VM instance.
func (p *AliyunProvider) GetVM(ctx context.Context, vmID string) (*provider.VMInfo, error) {
	// Always query ECS for live state. A read-through cache here would
	// return the stale Pending snapshot recorded at create time, so health
	// checks (VMReady) would never succeed.
	req := ecs.CreateDescribeInstancesRequest()
	req.RegionId = p.region
	req.InstanceIds = instanceIDsJSON(vmID)

	resp, err := p.ecsClient.DescribeInstances(req)
	if err != nil {
		return nil, fmt.Errorf("failed to describe instance: %w", err)
	}

	if len(resp.Instances.Instance) == 0 {
		return nil, fmt.Errorf("instance %s not found", vmID)
	}

	vm := mapEcsInstanceToVM(resp.Instances.Instance[0])
	p.mu.Lock()
	p.vms[vmID] = vm
	p.mu.Unlock()
	return vm, nil
}

// ListVMs lists all SandrPod-managed ECS instances in the configured region.
func (p *AliyunProvider) ListVMs(ctx context.Context) ([]*provider.VMInfo, error) {
	vms := make([]*provider.VMInfo, 0)
	pageNumber := 1
	const pageSize = 100
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		req := ecs.CreateDescribeInstancesRequest()
		req.RegionId = p.region
		req.PageNumber = requests.NewInteger(pageNumber)
		req.PageSize = requests.NewInteger(pageSize)
		// Filter to only instances created by SandrPod (via tag)
		req.Tag = &[]ecs.DescribeInstancesTag{
			{Key: "sandrpod", Value: "true"},
		}

		resp, err := p.ecsClient.DescribeInstances(req)
		if err != nil {
			return nil, fmt.Errorf("failed to describe instances: %w", err)
		}
		for _, inst := range resp.Instances.Instance {
			vms = append(vms, mapEcsInstanceToVM(inst))
		}
		// Stop when we've collected everything TotalCount reports, or the last
		// page returned fewer than a full page.
		if len(resp.Instances.Instance) < pageSize || len(vms) >= resp.TotalCount {
			break
		}
		pageNumber++
	}
	return vms, nil
}

// cloudAssistExecTimeout bounds how long ExecuteCommand waits for a
// CloudAssist invocation to reach a terminal state when the caller's
// context carries no deadline of its own. Bootstrap commands (e.g. Docker
// install) can run for minutes.
const cloudAssistExecTimeout = 10 * time.Minute

// cloudAssistCommandTimeout is how long the *remote* command may run before Cloud
// Assistant stops it. The API default is 60 s, which is short enough to kill a
// Docker install — the exact failure this constant exists to prevent.
const cloudAssistCommandTimeout = 10 * time.Minute

// cloudAssistRegistrationTimeout bounds how long we retry RunCommand while a
// freshly launched instance's CloudAssist agent is still starting up.
const cloudAssistRegistrationTimeout = 3 * time.Minute

// cloudAssistNotReadyErrorCodes are the Alibaba Cloud API error codes
// returned by RunCommand/InvokeCommand when the target instance's
// CloudAssist agent has not finished registering yet.
var cloudAssistNotReadyErrorCodes = map[string]bool{
	"InvalidInstance.NotActive":   true,
	"InstanceNotReady":            true,
	"InvalidParameter.InstanceId": true,
}

// invocationTerminalStatuses are the InvocationStatus values that indicate a
// CloudAssist command has finished running (successfully or not) and its
// result (ExitCode/Output) is final.
var invocationTerminalStatuses = map[string]bool{
	"Finished": true,
	"Success":  true,
	"Failed":   true,
	"Stopped":  true,
	"Timeout":  true,
}

// commandTimeoutStatuses are terminal *without* an exit code: the invocation was
// cut off. Reporting those as success is how a truncated Docker install became a
// "successful" bootstrap followed by "docker: command not found".
var commandTimeoutStatuses = map[string]bool{
	"Stopped": true,
	"Timeout": true,
}

// ExecuteCommand runs a shell command on the instance via the Alibaba Cloud
// CloudAssist service and waits for the result.
func (p *AliyunProvider) ExecuteCommand(ctx context.Context, vmID, command string) (*provider.CommandResult, error) {
	// A just-launched instance's CloudAssist agent needs time to register.
	// Until then RunCommand/InvokeCommand returns an instance-not-ready error
	// code; retry until accepted or this bound passes. Always applied: skipping
	// it when the caller has a deadline handed an agent that will never register
	// the caller's whole provisioning budget. WithTimeout still caps at that
	// deadline when it is sooner.
	sendCtx, cancel := context.WithTimeout(ctx, cloudAssistRegistrationTimeout)
	defer cancel()

	runReq := ecs.CreateRunCommandRequest()
	runReq.RegionId = p.region
	runReq.Type = "RunShellScript"
	runReq.CommandContent = command
	runReq.Name = fmt.Sprintf("sandrpod-%d", time.Now().Unix())
	runReq.InstanceId = &[]string{vmID}
	// Don't keep the command definition around after it finishes — we
	// create a fresh one per ExecuteCommand call, so retaining them would
	// leak against the CloudAssist command quota.
	runReq.KeepCommand = requests.NewBoolean(false)
	// Cloud Assistant's default is 60 s. A Docker install from get.docker.com takes
	// two or three minutes on a cold VM, so the default killed it mid-download — and
	// the timeout was then reported as a successful, silent install.
	runReq.Timeout = requests.NewInteger(int(cloudAssistCommandTimeout / time.Second))

	var runResp *ecs.RunCommandResponse
	for {
		var err error
		runResp, err = p.ecsClient.RunCommand(runReq)
		if err == nil {
			break
		}
		if isCloudAssistNotReady(err) {
			select {
			case <-sendCtx.Done():
				return nil, fmt.Errorf("instance %s not CloudAssist-ready before timeout: %w", vmID, err)
			case <-time.After(5 * time.Second):
				continue
			}
		}
		return nil, fmt.Errorf("failed to run command: %w", err)
	}
	invokeID := runResp.InvokeId

	// Bound the wait: honor an existing context deadline, otherwise apply a
	// default long enough for slow bootstrap commands.
	waitCtx := ctx
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, cloudAssistExecTimeout)
		defer cancel()
	}

	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-waitCtx.Done():
			return nil, fmt.Errorf("command %s on %s did not finish before timeout: %w", invokeID, vmID, waitCtx.Err())
		case <-ticker.C:
		}

		outputReq := ecs.CreateDescribeInvocationResultsRequest()
		outputReq.InstanceId = vmID
		outputReq.InvokeId = invokeID

		outputResp, err := p.ecsClient.DescribeInvocationResults(outputReq)
		if err != nil {
			// Only "not visible yet" is worth polling through. Every other
			// error (auth, throttling, wrong region) used to be swallowed until
			// the deadline and then reported as a timeout, which points the
			// reader at the command instead of the API.
			if isInvocationNotReady(err) {
				continue
			}
			return nil, fmt.Errorf("describe invocation %s on %s: %w", invokeID, vmID, err)
		}
		if outputResp == nil || len(outputResp.Invocation.InvocationResults.InvocationResult) == 0 {
			continue
		}

		result := outputResp.Invocation.InvocationResults.InvocationResult[0]
		if !invocationTerminalStatuses[result.InvocationStatus] {
			// Still Running/Pending — Output/ExitCode aren't final yet.
			continue
		}
		if commandTimeoutStatuses[result.InvocationStatus] {
			return nil, fmt.Errorf("command %s on %s: %s after %s (raise the timeout or shorten the command): %s",
				runResp.InvokeId, vmID, result.InvocationStatus, cloudAssistCommandTimeout,
				decodeCloudAssistOutput(result.Output))
		}

		exitCode := int(result.ExitCode)
		// A "Failed" invocation with no process exit code (a bootstrap script
		// that never started a process) reads as 0 otherwise, and the caller
		// treats that as success and marches on to "docker: command not found".
		if result.InvocationStatus == "Failed" && exitCode == 0 {
			exitCode = 1
		}
		stderr := result.ErrorInfo
		if stderr == "" && exitCode != 0 {
			stderr = decodeCloudAssistOutput(result.Output)
		}
		return &provider.CommandResult{
			// Cloud Assistant returns the command's output base64-encoded. Passing
			// it through untouched means every diagnostic from a VM is unreadable
			// exactly when it matters — after the VM has already been terminated.
			Output:     decodeCloudAssistOutput(result.Output),
			ExitCode:   exitCode,
			Stderr:     stderr,
			ExecutedAt: time.Now(),
		}, nil
	}
}

// isCloudAssistNotReady reports whether err is an Alibaba Cloud API error
// indicating the target instance's CloudAssist agent isn't ready yet.
func isCloudAssistNotReady(err error) bool {
	var apiErr aliyunerrors.Error
	if !errors.As(err, &apiErr) {
		return false
	}
	return cloudAssistNotReadyErrorCodes[apiErr.ErrorCode()]
}

// isNotFound reports the "this instance does not exist" refusal, which is the
// success outcome of a delete.
func isNotFound(err error) bool {
	var apiErr aliyunerrors.Error
	if !errors.As(err, &apiErr) {
		return false
	}
	code := apiErr.ErrorCode()
	return strings.Contains(code, "NotFound") || strings.Contains(code, "NotExist")
}

// isInvocationNotReady reports the transient "the invocation is not visible
// yet" error, which is worth polling through right after RunCommand.
func isInvocationNotReady(err error) bool {
	var apiErr aliyunerrors.Error
	if !errors.As(err, &apiErr) {
		return false
	}
	code := apiErr.ErrorCode()
	return strings.Contains(code, "NotFound") || strings.Contains(code, "NotExist") ||
		strings.Contains(code, "InvalidInvokeId")
}

// WaitUntilRunning blocks until the VM reaches the Running state or the timeout expires.
func (p *AliyunProvider) WaitUntilRunning(ctx context.Context, vmID string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout waiting for VM %s to be running", vmID)
		}

		vm, err := p.GetVM(ctx, vmID)
		if err != nil {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ticker.C:
				continue
			}
		}

		if vm.State == provider.VMStateRunning {
			return nil
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// GetHealthStatus returns the health status of a VM and its services.
func (p *AliyunProvider) GetHealthStatus(ctx context.Context, vmID string) (*provider.HealthStatus, error) {
	vm, err := p.GetVM(ctx, vmID)
	if err != nil {
		return nil, err
	}

	status := &provider.HealthStatus{
		VMReady: vm.State == provider.VMStateRunning,
	}

	return status, nil
}

// ListRegions returns all available Alibaba Cloud regions.
func (p *AliyunProvider) ListRegions(ctx context.Context) ([]string, error) {
	req := ecs.CreateDescribeRegionsRequest()

	resp, err := p.ecsClient.DescribeRegions(req)
	if err != nil {
		return nil, fmt.Errorf("failed to describe regions: %w", err)
	}

	regions := make([]string, 0, len(resp.Regions.Region))
	for _, r := range resp.Regions.Region {
		regions = append(regions, r.RegionId)
	}

	return regions, nil
}

// ListInstanceTypes returns all available ECS instance types for the given region.
func (p *AliyunProvider) ListInstanceTypes(ctx context.Context, region string) ([]*provider.InstanceType, error) {
	if region == "" {
		region = p.region
	}
	req := ecs.CreateDescribeInstanceTypesRequest()
	req.RegionId = region
	req.MaxResults = requests.NewInteger(100)

	// Aliyun has hundreds of instance types; the API pages them, and taking
	// only the first page silently hid most of the catalog (including every GPU
	// family past page one).
	types := make([]*provider.InstanceType, 0, 128)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		resp, err := p.ecsClient.DescribeInstanceTypes(req)
		if err != nil {
			return nil, fmt.Errorf("failed to describe instance types: %w", err)
		}
		for _, it := range resp.InstanceTypes.InstanceType {
			types = append(types, &provider.InstanceType{
				Name:      it.InstanceTypeId,
				CPU:       float64(it.CpuCoreCount),
				MemoryGiB: it.MemorySize,
				DiskGiB:   0,
				GPU:       it.GPUAmount,
				GPUType:   it.GPUSpec,
			})
		}
		if resp.NextToken == "" {
			break
		}
		req.NextToken = resp.NextToken
	}

	return types, nil
}

// GetDefaultImage returns the default (most recently created) system image
// ID for the given region.
func (p *AliyunProvider) GetDefaultImage(ctx context.Context, region string) (string, error) {
	p.mu.RLock()
	img, ok := p.imageCache[region]
	p.mu.RUnlock()
	if ok {
		return img, nil
	}

	// The bootstrap script installs Docker via apt and waits on cloud-init: it
	// assumes an Ubuntu, x86_64 system image. "Newest system image" without an
	// OS/architecture filter once returned an image whose boot mode did not
	// match ecs.e-c1m2.large, and RunInstances answered InvalidParameter.NotMatch
	// — a create that should never have been attempted.
	req := ecs.CreateDescribeImagesRequest()
	req.RegionId = region
	req.ImageOwnerAlias = "system"
	req.OSType = "linux"
	req.Architecture = "x86_64"
	req.Status = "Available"
	// The API paginates, ten per page by default, and in cn-hongkong the first
	// page held no Ubuntu at all — the ranking below never saw one and settled on
	// Alibaba Cloud Linux 4, whose package manager is dnf. The bootstrap then
	// tried apt-get and the create failed on the last step with a machine left
	// running. Ask for a page big enough to hold the families we rank.
	req.PageSize = requests.NewInteger(100)

	resp, err := p.ecsClient.DescribeImages(req)
	if err != nil {
		return "", fmt.Errorf("failed to describe images: %w", err)
	}

	if len(resp.Images.Image) == 0 {
		return "", fmt.Errorf("no linux x86_64 system image found in region %s", region)
	}

	// GPU-driver and CUDA variants of an image family only match GPU instance
	// types — on a plain instance type RunInstances answers NotMatch. The newest
	// Ubuntu in cn-hongkong is exactly such a variant, so usability is filtered
	// here rather than at the API level.
	usable := func(img ecs.Image) bool {
		n := strings.ToLower(img.OSName + " " + img.ImageId)
		return !strings.Contains(n, "gpu") && !strings.Contains(n, "cuda")
	}

	// DescribeImages does not guarantee ordering, so sort by CreationTime
	// explicitly rather than trusting Images[0]. Ubuntu wins over other distros
	// (the bootstrap is proven on it); newest otherwise.
	var newest *ecs.Image
	ubuntuNewest := ""
	for i := range resp.Images.Image {
		img := resp.Images.Image[i]
		if !usable(img) {
			continue
		}
		better := false
		if newest == nil {
			better = true
		} else if strings.Contains(img.OSName, "Ubuntu") {
			better = ubuntuNewest == "" || img.CreationTime > ubuntuNewest
		} else if ubuntuNewest == "" {
			better = img.CreationTime > newest.CreationTime
		}
		if better {
			if strings.Contains(img.OSName, "Ubuntu") {
				ubuntuNewest = img.CreationTime
			}
			newest = &resp.Images.Image[i]
		}
	}
	if newest == nil {
		return "", fmt.Errorf("no usable linux x86_64 system image found in region %s (gpu/cuda variants excluded)", region)
	}

	p.mu.Lock()
	p.imageCache[region] = newest.ImageId
	p.mu.Unlock()

	return newest.ImageId, nil
}

// Cleanup removes all SandrPod-managed VMs in this provider's region.
//
// It has no caller in the server, but an embedding build can reach it, and what
// it does is not scoped to a workspace: the tag it filters on is set by every
// tenant's VMs. A destructive, all-tenant sweep is opt-in — set
// SANDRPOD_ALIYUN_ALLOW_CLEANUP=1 to arm it — and it says what it is about to do
// first. (The AWS driver has the same gate; without one, a stray call wipes the
// region.)
func (p *AliyunProvider) Cleanup(ctx context.Context) error {
	if os.Getenv("SANDRPOD_ALIYUN_ALLOW_CLEANUP") != "1" {
		return fmt.Errorf("aliyun Cleanup deletes every SandrPod-managed instance in %s regardless of workspace; "+
			"set SANDRPOD_ALIYUN_ALLOW_CLEANUP=1 to confirm that is what you want", p.region)
	}
	vms, err := p.ListVMs(ctx)
	if err != nil {
		return err
	}

	log.Printf("[aliyun] Cleanup: deleting %d SandrPod instance(s) in %s", len(vms), p.region)
	for _, vm := range vms {
		if err := p.DeleteVM(ctx, vm.ID); err != nil {
			// Log the error but continue cleaning up remaining VMs
			log.Printf("[aliyun] Cleanup: failed to delete VM %s: %v", vm.ID, err)
		}
	}

	return nil
}

// decodeCloudAssistOutput decodes what Cloud Assistant returned. It is documented
// as base64; older agents and some error paths return plain text, so a failed
// decode is not an error — it is the plain-text case.
func decodeCloudAssistOutput(out string) string {
	if out == "" {
		return ""
	}
	if decoded, err := base64.StdEncoding.DecodeString(out); err == nil {
		return string(decoded)
	}
	return out
}
