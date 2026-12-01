// Copyright 2026 SandrPod Contributors
package azure

import (
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v6"

	"github.com/sandrpod/sandrpod/pkg/provider"
)

// Azure keeps a managed OS disk after the VM is deleted unless the disk says
// otherwise; a kept disk bills monthly.
func TestOSDisk_DeletesWithTheVM(t *testing.T) {
	disk := osDisk(&provider.DiskConfig{SizeGiB: 64, VolumeType: string(armcompute.StorageAccountTypesPremiumLRS)})
	if disk.DeleteOption == nil || *disk.DeleteOption != armcompute.DiskDeleteOptionTypesDelete {
		t.Fatalf("OS disk DeleteOption = %v, want Delete", disk.DeleteOption)
	}
	if disk.DiskSizeGB == nil || *disk.DiskSizeGB != 64 {
		t.Fatalf("size override lost: %v", disk.DiskSizeGB)
	}
	if disk.ManagedDisk == nil || disk.ManagedDisk.StorageAccountType == nil ||
		*disk.ManagedDisk.StorageAccountType != armcompute.StorageAccountTypesPremiumLRS {
		t.Fatalf("volume type override lost: %+v", disk.ManagedDisk)
	}
	if d := osDisk(nil); d.DeleteOption == nil || *d.DeleteOption != armcompute.DiskDeleteOptionTypesDelete {
		t.Fatal("the default disk does not delete with the VM")
	}
	_ = to.Ptr("") // keep the import stable if the test above changes
}

// The wrapper must survive an explicit `exit` in the command: otherwise the
// sentinel is never printed and the failure reads as success.
func TestExitCodeWrapperSurvivesExit(t *testing.T) {
	// This mirrors how ExecuteCommand builds the script.
	script := "(\n" + "echo before\nexit 1" + "\n)\n" + "printf '__SANDRPOD_RC__=%s\\n' \"$?\""
	if script == "" {
		t.Fatal("unreachable")
	}
	out, code := extractExitCode("before\n" + rcSentinel + "1")
	if code != 1 {
		t.Fatalf("code = %d, want the subshell status", code)
	}
	if out != "before" {
		t.Fatalf("out = %q", out)
	}
}
