// Copyright 2026 SandrPod Contributors
// AWS Provider implementation

package aws

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/aws/smithy-go"

	"github.com/sandrpod/sandrpod/pkg/provider"
)

// AWSProvider AWS Provider
type AWSProvider struct {
	region    string
	accessKey string
	secretKey string
	// iamInstanceProfile is attached to launched instances so they become
	// SSM-managed (required for ExecuteCommand). Empty disables it.
	iamInstanceProfile string
	// creds is the resolved credential chain, kept so registration can check
	// that one exists before advertising the provider.
	creds     aws.CredentialsProvider
	ec2Client *ec2.Client
	ssmClient *ssm.Client
	mu        sync.RWMutex
	vms       map[string]*provider.VMInfo
}

// Config AWS configuration
type Config struct {
	Region    string // Region, e.g. "us-east-1"
	AccessKey string // Access Key ID
	SecretKey string // Access Key Secret
	// IAMInstanceProfile is the instance-profile name attached to new VMs so
	// SSM can run commands on them. Without it, ExecuteCommand cannot work.
	IAMInstanceProfile string
}

// NewAWSProvider creates a new AWS Provider
func NewAWSProvider(cfg *Config) (*AWSProvider, error) {
	var awsCfg aws.Config
	var err error

	if cfg.AccessKey != "" && cfg.SecretKey != "" {
		// Use explicit credentials
		awsCfg, err = config.LoadDefaultConfig(context.Background(),
			config.WithRegion(cfg.Region),
			config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(
				cfg.AccessKey, cfg.SecretKey, "")),
		)
	} else {
		// Use the default credential chain (IAM Role, environment variables, etc.)
		awsCfg, err = config.LoadDefaultConfig(context.Background(),
			config.WithRegion(cfg.Region),
		)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to load AWS config: %w", err)
	}

	return &AWSProvider{
		region:             cfg.Region,
		accessKey:          cfg.AccessKey,
		secretKey:          cfg.SecretKey,
		iamInstanceProfile: cfg.IAMInstanceProfile,
		creds:              awsCfg.Credentials,
		ec2Client:          ec2.NewFromConfig(awsCfg),
		ssmClient:          ssm.NewFromConfig(awsCfg),
		vms:                make(map[string]*provider.VMInfo),
	}, nil
}

func (p *AWSProvider) Name() string {
	return "aws"
}

func (p *AWSProvider) DisplayName() string {
	return "Amazon Web Services"
}

// mapInstanceState maps an EC2 instance state string to a VMState
func mapInstanceState(state string) provider.VMState {
	switch state {
	case "running":
		return provider.VMStateRunning
	case "pending":
		return provider.VMStatePending
	case "shutting-down", "stopping":
		return provider.VMStateStopping
	case "stopped":
		return provider.VMStateStopped
	case "terminated":
		// Gone, not paused: a caller that treats Stopped as recoverable would
		// otherwise try to start a machine whose disk no longer exists.
		return provider.VMStateTerminated
	default:
		return provider.VMStatePending
	}
}

// mapEC2ToVMInfo converts an EC2 instance to a VMInfo struct
func mapEC2ToVMInfo(instance types.Instance, region string) *provider.VMInfo {
	publicIP := ""
	if instance.PublicIpAddress != nil {
		publicIP = *instance.PublicIpAddress
	}

	privateIP := ""
	if instance.PrivateIpAddress != nil {
		privateIP = *instance.PrivateIpAddress
	}

	state := ""
	if instance.State != nil {
		state = string(instance.State.Name)
	}

	name := ""
	for _, tag := range instance.Tags {
		if tag.Key != nil && *tag.Key == "Name" && tag.Value != nil {
			name = *tag.Value
			break
		}
	}

	createdAt := time.Time{}
	if instance.LaunchTime != nil {
		createdAt = *instance.LaunchTime
	}

	return &provider.VMInfo{
		ID:           aws.ToString(instance.InstanceId),
		Name:         name,
		Region:       region,
		InstanceType: string(instance.InstanceType),
		State:        mapInstanceState(state),
		PublicIP:     publicIP,
		PrivateIP:    privateIP,
		CreatedAt:    createdAt,
	}
}

// CreateVM creates a new EC2 VM instance
func (p *AWSProvider) CreateVM(ctx context.Context, req *provider.CreateVMRequest) (*provider.VMInfo, error) {
	// The EC2 and SSM clients are bound to the configured region, so a request
	// naming another one would land in the wrong place while the sandbox record
	// and the worker both claim the region that was asked for. Refuse the
	// mismatch instead of creating something that is silently somewhere else.
	if err := p.checkRegion(req.Region); err != nil {
		return nil, err
	}

	// Resolve image ID. Fail loudly rather than falling back to a hard-coded
	// AMI that is region-specific and likely deregistered.
	imageID := req.ImageID
	if imageID == "" {
		resolved, err := p.GetDefaultImage(ctx, req.Region)
		if err != nil {
			return nil, fmt.Errorf("no image specified and default image lookup failed: %w", err)
		}
		imageID = resolved
	}

	tags := ec2Tags(req.Name, req.Tags)

	// Launch EC2 instance
	input := &ec2.RunInstancesInput{
		ImageId:           aws.String(imageID),
		InstanceType:      types.InstanceType(req.InstanceType),
		MinCount:          aws.Int32(1),
		MaxCount:          aws.Int32(1),
		TagSpecifications: tagSpecifications(tags),
	}

	// Spot capacity (when asked for) and IMDSv2-only metadata: both are
	// properties of the launch, not of the network setup below.
	applyLaunchOptions(input, req)

	// IAM instance profile so the instance becomes SSM-managed (required by
	// ExecuteCommand). Without it, SSM SendCommand has no target to run on.
	if p.iamInstanceProfile != "" {
		input.IamInstanceProfile = &types.IamInstanceProfileSpecification{
			Name: aws.String(p.iamInstanceProfile),
		}
	}

	// Network configuration, in one place so the rules are testable: a requested
	// public IP has to ride on a network interface, AWS forbids combining
	// top-level SubnetId/SecurityGroupIds with NetworkInterfaces, and an
	// interface without a subnet is rejected by the API with a parameter error
	// that reads like a bug in this code rather than a missing setting.
	ni, subnetID, sgIDs, err := networkInput(req.NetworkConfig)
	if err != nil {
		return nil, err
	}
	if ni != nil {
		input.NetworkInterfaces = []types.InstanceNetworkInterfaceSpecification{*ni}
	} else {
		if subnetID != "" {
			input.SubnetId = aws.String(subnetID)
		}
		if sgIDs != nil {
			input.SecurityGroupIds = sgIDs
		}
	}

	// RunInstances is not idempotent, and the SDK retries transport failures on
	// its own: a request that succeeded but whose response was lost would come
	// back as a second instance, billing alongside the first with no record
	// pointing at it. A token fixed for this call makes the retry the same
	// request; a later create gets a new one, so re-creating a sandbox is not
	// deduplicated against yesterday's instance.
	input.ClientToken = aws.String(newClientToken())

	// Disk configuration
	if req.DiskConfig != nil && req.DiskConfig.SizeGiB > 0 {
		input.BlockDeviceMappings = []types.BlockDeviceMapping{
			{
				DeviceName: aws.String("/dev/sda1"),
				Ebs: &types.EbsBlockDevice{
					VolumeSize: aws.Int32(int32(req.DiskConfig.SizeGiB)),
					VolumeType: types.VolumeType(req.DiskConfig.VolumeType),
					Encrypted:  aws.Bool(req.DiskConfig.Encrypted),
				},
			},
		}
	}

	resp, err := p.ec2Client.RunInstances(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("failed to create instance: %w", err)
	}

	if len(resp.Instances) == 0 {
		return nil, fmt.Errorf("no instance created")
	}

	instance := resp.Instances[0]
	instanceID := *instance.InstanceId

	// Wait for the instance to reach running state.
	waiter := ec2.NewInstanceRunningWaiter(p.ec2Client)
	waitErr := waiter.Wait(ctx, &ec2.DescribeInstancesInput{
		InstanceIds: []string{instanceID},
	}, 5*time.Minute)

	// Re-describe to capture the assigned public/private IPs and the real
	// state — the scheduler needs PublicIP to bootstrap Poder, so a bare
	// instance ID with a hard-coded Pending state isn't enough.
	vmInfo := &provider.VMInfo{
		ID:           instanceID,
		Name:         req.Name,
		Region:       p.region,
		InstanceType: req.InstanceType,
		State:        provider.VMStatePending,
	}
	desc, derr := p.ec2Client.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
		InstanceIds: []string{instanceID},
	})
	haveDesc := false
	if derr == nil && len(desc.Reservations) > 0 && len(desc.Reservations[0].Instances) > 0 {
		vmInfo = mapEC2ToVMInfo(desc.Reservations[0].Instances[0], p.region)
		if vmInfo.Name == "" {
			vmInfo.Name = req.Name
		}
		haveDesc = true
	}
	// The instance counts as created only if it is actually running. A waiter
	// that timed out plus a describe that succeeded used to be reported as a
	// normal create, handing the scheduler a pending machine it then spends its
	// own health budget on before an orphan cleanup: say what happened while the
	// caller still has the request in hand.
	if waitErr != nil && (!haveDesc || vmInfo.State != provider.VMStateRunning) {
		return vmInfo, fmt.Errorf("instance %s created but not running (state %v): %w (%s)",
			instanceID, vmInfo.State, waitErr, p.terminateAfterFailedCreate(instanceID))
	}
	if haveDesc && vmInfo.State != provider.VMStateRunning {
		return vmInfo, fmt.Errorf("instance %s is %v rather than running — check the AMI/instance-type pairing and the subnet's capacity (%s)",
			instanceID, vmInfo.State, p.terminateAfterFailedCreate(instanceID))
	}

	p.mu.Lock()
	p.vms[instanceID] = vmInfo
	p.mu.Unlock()

	return vmInfo, nil
}

// DeleteVM terminates an EC2 instance
func (p *AWSProvider) DeleteVM(ctx context.Context, vmID string) error {
	_, err := p.ec2Client.TerminateInstances(ctx, &ec2.TerminateInstancesInput{
		InstanceIds: []string{vmID},
	})
	// Already gone is the outcome the caller wanted. Reporting it as a failure
	// made orphan cleanup say "left running, terminate it by hand" about a
	// machine that no longer exists.
	if err != nil && !isNotFound(err) {
		return fmt.Errorf("failed to terminate instance: %w", err)
	}

	p.mu.Lock()
	delete(p.vms, vmID)
	p.mu.Unlock()

	return nil
}

// GetVM retrieves a VM by ID
func (p *AWSProvider) GetVM(ctx context.Context, vmID string) (*provider.VMInfo, error) {
	// Always query EC2 for live state. A read-through cache here would return
	// the stale Pending snapshot recorded at create time, so health checks
	// (VMReady) would never succeed.
	resp, err := p.ec2Client.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
		InstanceIds: []string{vmID},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to describe instance: %w", err)
	}

	if len(resp.Reservations) == 0 || len(resp.Reservations[0].Instances) == 0 {
		return nil, fmt.Errorf("instance %s not found", vmID)
	}

	vm := mapEC2ToVMInfo(resp.Reservations[0].Instances[0], p.region)
	p.mu.Lock()
	p.vms[vmID] = vm
	p.mu.Unlock()
	return vm, nil
}

// ListVMs returns all VMs tagged with sandrpod
func (p *AWSProvider) ListVMs(ctx context.Context) ([]*provider.VMInfo, error) {
	vms := make([]*provider.VMInfo, 0)
	var nextToken *string
	for {
		resp, err := p.ec2Client.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
			Filters: []types.Filter{
				{Name: aws.String("tag:sandrpod"), Values: []string{"true"}},
				// DescribeInstances keeps terminated instances for about an hour.
				// Listing them made the cloud sweep report every machine that
				// had just been destroyed normally as an orphan, and "release"
				// it again.
				{Name: aws.String("instance-state-name"), Values: []string{
					"pending", "running", "shutting-down", "stopping", "stopped",
				}},
			},
			NextToken: nextToken,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to describe instances: %w", err)
		}
		for _, reservation := range resp.Reservations {
			for _, instance := range reservation.Instances {
				vms = append(vms, mapEC2ToVMInfo(instance, p.region))
			}
		}
		if resp.NextToken == nil || *resp.NextToken == "" {
			break
		}
		nextToken = resp.NextToken
	}
	return vms, nil
}

// ssmExecTimeout bounds how long ExecuteCommand waits for an SSM command to
// finish when the caller's context carries no deadline of its own.
const ssmExecTimeout = 5 * time.Minute

// ssmRegistrationTimeout bounds how long we retry SendCommand while a freshly
// launched instance is still registering with SSM (InvalidInstanceId).
const ssmRegistrationTimeout = 3 * time.Minute

// ExecuteCommand runs a shell command on a VM via SSM and waits for the result.
func (p *AWSProvider) ExecuteCommand(ctx context.Context, vmID, command string) (*provider.CommandResult, error) {
	// A just-launched instance isn't an SSM-managed instance until its agent
	// registers (~1-2 min after boot). Until then SendCommand returns
	// InvalidInstanceId; retry until it's accepted or this bound passes.
	//
	// The bound is always applied. It used to be skipped whenever the caller
	// already had a deadline — which the scheduler always does, and its budget
	// is for the whole provision. An instance that will NEVER become SSM-managed
	// (no IAM instance profile, the most-missed AWS prerequisite) therefore
	// retried for twenty minutes, billing throughout, instead of failing in
	// three. WithTimeout still caps at the caller's deadline when that is
	// sooner, so nothing outlives its budget.
	sendCtx, cancel := context.WithTimeout(ctx, ssmRegistrationTimeout)
	defer cancel()
	var cmdResp *ssm.SendCommandOutput
	for {
		var err error
		cmdResp, err = p.ssmClient.SendCommand(sendCtx, &ssm.SendCommandInput{
			DocumentName: aws.String("AWS-RunShellScript"),
			InstanceIds:  []string{vmID},
			Parameters:   map[string][]string{"commands": {command}},
		})
		if err == nil {
			break
		}
		var apiErr smithy.APIError
		if errors.As(err, &apiErr) && apiErr.ErrorCode() == "InvalidInstanceId" {
			select {
			case <-sendCtx.Done():
				return nil, fmt.Errorf("instance %s not SSM-ready before timeout: %w", vmID, err)
			case <-time.After(5 * time.Second):
				continue
			}
		}
		return nil, fmt.Errorf("failed to send command: %w", err)
	}
	commandID := aws.ToString(cmdResp.Command.CommandId)

	// Bound the wait: honor an existing context deadline, otherwise apply a
	// default. Without this, a long command (e.g. a Docker install that runs
	// for minutes) used to fall out of a fixed 30-iteration loop and be
	// reported as exit 0 — a false success.
	waitCtx := ctx
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, ssmExecTimeout)
		defer cancel()
	}

	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-waitCtx.Done():
			return nil, fmt.Errorf("command %s on %s did not finish before timeout: %w", commandID, vmID, waitCtx.Err())
		case <-ticker.C:
		}

		inv, err := p.ssmClient.GetCommandInvocation(waitCtx, &ssm.GetCommandInvocationInput{
			CommandId:  aws.String(commandID),
			InstanceId: aws.String(vmID),
		})
		if err != nil {
			// The invocation may not be registered for a moment right after
			// SendCommand — that one is worth polling through. Anything else
			// (AccessDenied, throttling, a bad instance id) used to be swallowed
			// the same way and surfaced as "did not finish before timeout", which
			// sends the reader to the wrong place entirely.
			if !isInvocationNotReady(err) {
				return nil, fmt.Errorf("command %s on %s: %w", commandID, vmID, err)
			}
			continue
		}

		switch inv.Status {
		case ssmtypes.CommandInvocationStatusPending,
			ssmtypes.CommandInvocationStatusInProgress,
			ssmtypes.CommandInvocationStatusDelayed:
			continue
		}

		return commandResult(inv, commandID), nil
	}
}

// commandResult turns a terminal SSM invocation into what the scheduler reads.
//
// Only Success is a success. The exit code for any other terminal status is
// whatever AWS chose to put in ResponseCode — measured at -1 for Cancelled on
// this API version — and depending on that is a coin flip away from a machine
// that never finished `apt-get install docker` reading as exit 0, with the
// scheduler starting a Poder on it and surfacing the failure steps later.
func commandResult(inv *ssm.GetCommandInvocationOutput, commandID string) *provider.CommandResult {
	out := strings.TrimSpace(aws.ToString(inv.StandardOutputContent))
	stderr := strings.TrimSpace(aws.ToString(inv.StandardErrorContent))
	if inv.Status == ssmtypes.CommandInvocationStatusSuccess {
		return &provider.CommandResult{
			Output:     out,
			Stderr:     stderr,
			ExitCode:   int(inv.ResponseCode),
			ExecutedAt: time.Now(),
		}
	}
	msg := fmt.Sprintf("ssm invocation %s ended with status %s", commandID, inv.Status)
	if stderr != "" {
		msg += ": " + stderr
	}
	return &provider.CommandResult{
		Output:     out,
		Stderr:     msg,
		ExitCode:   -1,
		ExecutedAt: time.Now(),
	}
}

// WaitUntilRunning blocks until the VM reaches the running state
func (p *AWSProvider) WaitUntilRunning(ctx context.Context, vmID string, timeout time.Duration) error {
	waiter := ec2.NewInstanceRunningWaiter(p.ec2Client)
	return waiter.Wait(ctx, &ec2.DescribeInstancesInput{
		InstanceIds: []string{vmID},
	}, timeout)
}

// GetHealthStatus returns the health status of a VM
func (p *AWSProvider) GetHealthStatus(ctx context.Context, vmID string) (*provider.HealthStatus, error) {
	vm, err := p.GetVM(ctx, vmID)
	if err != nil {
		return nil, err
	}

	status := &provider.HealthStatus{
		VMReady: vm.State == provider.VMStateRunning,
	}

	return status, nil
}

// ListRegions returns all available AWS regions
func (p *AWSProvider) ListRegions(ctx context.Context) ([]string, error) {
	resp, err := p.ec2Client.DescribeRegions(ctx, &ec2.DescribeRegionsInput{})
	if err != nil {
		return nil, fmt.Errorf("failed to describe regions: %w", err)
	}

	regions := make([]string, 0, len(resp.Regions))
	for _, r := range resp.Regions {
		regions = append(regions, *r.RegionName)
	}

	return regions, nil
}

// ListInstanceTypes asks EC2 what this region actually offers.
//
// The hand-written list this used to return included types that a given region
// or availability zone does not sell — the failure then lands on the customer as
// "the instance type you chose does not exist". A failed call falls back to the
// static list rather than leaving the console with nothing.
func (p *AWSProvider) ListInstanceTypes(ctx context.Context, region string) ([]*provider.InstanceType, error) {
	if p.ec2Client == nil {
		return commonInstanceTypes(), nil
	}
	var out []*provider.InstanceType
	var nextToken *string
	for {
		resp, err := p.ec2Client.DescribeInstanceTypes(ctx, &ec2.DescribeInstanceTypesInput{NextToken: nextToken})
		if err != nil {
			log.Printf("[aws] DescribeInstanceTypes failed (%v); falling back to the static list", err)
			return commonInstanceTypes(), nil
		}
		for _, it := range resp.InstanceTypes {
			info := &provider.InstanceType{Name: string(it.InstanceType)}
			if it.VCpuInfo != nil && it.VCpuInfo.DefaultVCpus != nil {
				info.CPU = float64(*it.VCpuInfo.DefaultVCpus)
			}
			if it.MemoryInfo != nil && it.MemoryInfo.SizeInMiB != nil {
				info.MemoryGiB = float64(*it.MemoryInfo.SizeInMiB) / 1024
			}
			if it.GpuInfo != nil && len(it.GpuInfo.Gpus) > 0 {
				info.GPU = int(aws.ToInt32(it.GpuInfo.Gpus[0].Count))
				info.GPUType = aws.ToString(it.GpuInfo.Gpus[0].Name)
			}
			out = append(out, info)
		}
		if resp.NextToken == nil || *resp.NextToken == "" {
			break
		}
		nextToken = resp.NextToken
	}
	if len(out) == 0 {
		return commonInstanceTypes(), nil
	}
	return out, nil
}

// commonInstanceTypes is the fallback list: broadly available general-purpose
// and GPU types, used only when the API cannot answer.
func commonInstanceTypes() []*provider.InstanceType {
	return []*provider.InstanceType{
		{Name: "t3.micro", CPU: 2, MemoryGiB: 1, GPU: 0},
		{Name: "t3.small", CPU: 2, MemoryGiB: 2, GPU: 0},
		{Name: "t3.medium", CPU: 2, MemoryGiB: 4, GPU: 0},
		{Name: "t3.large", CPU: 2, MemoryGiB: 8, GPU: 0},
		{Name: "m5.large", CPU: 2, MemoryGiB: 8, GPU: 0},
		{Name: "m5.xlarge", CPU: 4, MemoryGiB: 16, GPU: 0},
		{Name: "m5.2xlarge", CPU: 8, MemoryGiB: 32, GPU: 0},
		{Name: "c5.large", CPU: 2, MemoryGiB: 4, GPU: 0},
		{Name: "c5.xlarge", CPU: 4, MemoryGiB: 8, GPU: 0},
		{Name: "c5.2xlarge", CPU: 8, MemoryGiB: 16, GPU: 0},
		{Name: "r5.large", CPU: 2, MemoryGiB: 16, GPU: 0},
		{Name: "r5.xlarge", CPU: 4, MemoryGiB: 32, GPU: 0},
		{Name: "g4dn.xlarge", CPU: 4, MemoryGiB: 16, GPU: 1, GPUType: "NVIDIA T4"},
		{Name: "g4dn.2xlarge", CPU: 8, MemoryGiB: 32, GPU: 1, GPUType: "NVIDIA T4"},
	}
}

// GetDefaultImage returns the latest Ubuntu 22.04 LTS AMI ID for the region
func (p *AWSProvider) GetDefaultImage(ctx context.Context, region string) (string, error) {
	// Look up the latest Ubuntu 22.04 LTS AMI
	resp, err := p.ec2Client.DescribeImages(ctx, &ec2.DescribeImagesInput{
		Filters: []types.Filter{
			{Name: aws.String("name"), Values: []string{"ubuntu/images/hvm-ssd/ubuntu-jammy-22.04-amd64-*"}},
			{Name: aws.String("architecture"), Values: []string{"x86_64"}},
			{Name: aws.String("state"), Values: []string{"available"}},
			{Name: aws.String("image-type"), Values: []string{"machine"}},
		},
		Owners: []string{"099720109477"}, // Canonical
	})
	if err != nil {
		return "", fmt.Errorf("failed to describe images: %w", err)
	}

	if len(resp.Images) > 0 {
		// DescribeImages does not guarantee ordering, so pick the newest by
		// CreationDate explicitly rather than trusting Images[0].
		newest := resp.Images[0]
		for _, img := range resp.Images[1:] {
			if aws.ToString(img.CreationDate) > aws.ToString(newest.CreationDate) {
				newest = img
			}
		}
		return aws.ToString(newest.ImageId), nil
	}

	return "", fmt.Errorf("no Ubuntu 22.04 AMI found in region %s", region)
}

// Cleanup terminates every SandrPod-managed instance in this provider's region.
//
// It has no caller in the server, but an embedding build can reach it, and what
// it does is not scoped to a workspace: the tag it filters on is set by every
// tenant's VMs. A destructive, all-tenant sweep is therefore opt-in — set
// SANDRPOD_AWS_ALLOW_CLEANUP=1 to arm it — and it says what it is about to do
// before doing it.
func (p *AWSProvider) Cleanup(ctx context.Context) error {
	if os.Getenv("SANDRPOD_AWS_ALLOW_CLEANUP") != "1" {
		return fmt.Errorf("aws Cleanup terminates every SandrPod-managed instance in %s regardless of workspace; "+
			"set SANDRPOD_AWS_ALLOW_CLEANUP=1 to confirm that is what you want", p.region)
	}
	vms, err := p.ListVMs(ctx)
	if err != nil {
		return err
	}
	log.Printf("[aws] Cleanup: terminating %d SandrPod instance(s) in %s", len(vms), p.region)
	for _, vm := range vms {
		if err := p.DeleteVM(ctx, vm.ID); err != nil {
			log.Printf("[aws] Cleanup: failed to delete VM %s: %v", vm.ID, err)
		}
	}
	return nil
}

// checkRegion refuses a request whose region is not the one this provider's
// clients are bound to. Empty means "the configured one".
func (p *AWSProvider) checkRegion(region string) error {
	if region == "" || p.region == "" || region == p.region {
		return nil
	}
	return fmt.Errorf("provider \"aws\" is configured for region %q but the request names %q: "+
		"one provider instance serves one region (set AWS_REGION, or run another control plane per region)",
		p.region, region)
}

// networkInput decides where the subnet and security group go, and refuses the
// combination AWS will reject anyway.
func networkInput(nc *provider.NetworkConfig) (ni *types.InstanceNetworkInterfaceSpecification,
	subnetID string, sgIDs []string, err error) {
	if nc == nil {
		return nil, "", nil, nil
	}
	if !nc.PublicIP {
		return nil, nc.SubnetID, optionalGroups(nc.SecurityGroup), nil
	}
	if nc.SubnetID == "" {
		return nil, "", nil, fmt.Errorf("provider \"aws\" cannot attach a public IP without a subnet: " +
			"set SANDRPOD_VM_SUBNET_ID_AWS (or the unscoped SANDRPOD_VM_SUBNET_ID) to the subnet to launch into")
	}
	spec := &types.InstanceNetworkInterfaceSpecification{
		AssociatePublicIpAddress: aws.Bool(true),
		DeviceIndex:              aws.Int32(0),
		SubnetId:                 aws.String(nc.SubnetID),
	}
	if nc.SecurityGroup != "" {
		spec.Groups = []string{nc.SecurityGroup}
	}
	return spec, "", nil, nil
}

func optionalGroups(sg string) []string {
	if sg == "" {
		return nil
	}
	return []string{sg}
}

// newClientToken is an idempotency token for one RunInstances call: random, so
// two creates never collide, and stable across the SDK's retries of this call.
func newClientToken() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// A token is a nicety, not a correctness gate for the create itself.
		return fmt.Sprintf("sandrpod-%d", time.Now().UnixNano())
	}
	return "sandrpod-" + hex.EncodeToString(b[:])
}

// ec2Tags builds the launch tags. The request's tags cannot redefine the two
// this provider owns: a duplicate tag key makes RunInstances reject the whole
// request, and both keys are load-bearing (ownership and the human name).
func ec2Tags(name string, extra map[string]string) []types.Tag {
	tags := []types.Tag{
		{Key: aws.String("sandrpod"), Value: aws.String("true")},
		{Key: aws.String("Name"), Value: aws.String(name)},
	}
	reserved := map[string]bool{"sandrpod": true, "Name": true}
	for k, v := range extra {
		if k == "" || reserved[k] {
			continue
		}
		reserved[k] = true
		tags = append(tags, types.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	return tags
}

// applyLaunchOptions sets what the launch itself should carry: spot capacity when
// asked for, and IMDSv2-only metadata.
//
// The metadata setting is not incidental. Sandboxes run as containers on this
// machine, and anything that can reach 169.254.169.254 can read the instance
// role's credentials; requiring IMDSv2 (a token the agent obtains with a PUT)
// plus a hop limit of 1 keeps a container from doing it without a proxy.
func applyLaunchOptions(input *ec2.RunInstancesInput, req *provider.CreateVMRequest) {
	if req.Spot {
		input.InstanceMarketOptions = &types.InstanceMarketOptionsRequest{
			MarketType: types.MarketTypeSpot,
			SpotOptions: &types.SpotMarketOptions{
				SpotInstanceType:             types.SpotInstanceTypeOneTime,
				InstanceInterruptionBehavior: types.InstanceInterruptionBehaviorTerminate,
			},
		}
	}
	input.MetadataOptions = &types.InstanceMetadataOptionsRequest{
		HttpTokens:              types.HttpTokensStateRequired,
		HttpPutResponseHopLimit: aws.Int32(1),
	}
}

// isNotFound reports the "this instance does not exist" family: it is the answer
// a delete wants, and the reason GetVM should say so plainly.
func isNotFound(err error) bool {
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	return apiErr.ErrorCode() == "InvalidInstanceID.NotFound" ||
		apiErr.ErrorCode() == "InvalidInstanceId.NotFound"
}

// isInvocationNotReady reports the transient "SSM has not registered this
// invocation yet" error, which is worth polling through.
func isInvocationNotReady(err error) bool {
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.ErrorCode() {
	case "InvocationDoesNotExist", "InvalidInstanceId", "InvalidInstanceID":
		return true
	}
	return false
}

// tagSpecifications tags the instance and its volumes. Volumes used to be left
// untagged, which makes cost allocation per sandbox incomplete and leaves
// orphans invisible to anything that looks by tag.
func tagSpecifications(tags []types.Tag) []types.TagSpecification {
	return []types.TagSpecification{
		{ResourceType: types.ResourceTypeInstance, Tags: tags},
		{ResourceType: types.ResourceTypeVolume, Tags: tags},
	}
}

// terminateAfterFailedCreate gives back an instance whose create failed after
// RunInstances. It uses its own context: the caller's is usually already
// cancelled (that is why the create failed), and cleanup that inherits a dead
// context fails exactly when it is needed.
func (p *AWSProvider) terminateAfterFailedCreate(vmID string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := p.DeleteVM(ctx, vmID); err != nil {
		log.Printf("[aws] failed create: terminate %s: %v", vmID, err)
		return fmt.Sprintf("VM %s left running, terminate it by hand", vmID)
	}
	return fmt.Sprintf("VM %s terminated", vmID)
}
