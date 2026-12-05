package pricing

import "testing"

func TestGCPNATMonthlyCents(t *testing.T) {
	if _, al := GCPNATMonthlyCents(2, 0); !al {
		t.Error("no VM count must say at least")
	}
	if _, al := GCPNATMonthlyCents(2, 5); al {
		t.Error("a VM count is exact")
	}
	// exact: 10 VMs = 10 x 1400 micro x 730 h = $10.22 = 1022 cents; 40 VMs hit the gateway cap: 44000 micro x 730 h = $32.12
	if c, _ := GCPNATMonthlyCents(1, 10); c != 365+1022 {
		t.Errorf("10 vms: %d", c)
	}
	if c, _ := GCPNATMonthlyCents(1, 40); c != 365+3212 {
		t.Errorf("40 vms: %d", c)
	}
	if c, _ := GCPNATMonthlyCents(2, 0); c != 730 {
		t.Errorf("2 ips: %d", c)
	}
}
