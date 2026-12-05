package pricing

import "github.com/cursopic/phrontis/internal/report"

// Cloud NAT public prices, from https://cloud.google.com/nat/pricing, as given for the build on 2026-11-29 (spec 052). Micro-dollars per hour,
// so the math stays in integers. Processing ($0.045 per GiB) is not used: an idle gateway carries no data.
const (
	GCPNATVMHourMicro      = 1400  // $0.0014 per VM per hour, up to 32 VMs
	GCPNATGatewayHourMicro = 44000 // $0.044 per hour per gateway above 32 VMs
	GCPNATIPHourMicro      = 5000  // $0.005 per external IP per hour
	GCPNATVMCap            = 32
)

// GCPNATMonthlyCents is the monthly cost of an idle Cloud NAT gateway in USD cents. ips is the number of external IPs, vms the number of VMs
// that use it (0 = not known). Without the VM count only the IPs are counted, so the figure is a lower bound: atLeast is true.
func GCPNATMonthlyCents(ips, vms int) (cents int64, atLeast bool) {
	micro := int64(ips) * GCPNATIPHourMicro
	if vms > 0 {
		micro += min(int64(vms)*GCPNATVMHourMicro, GCPNATGatewayHourMicro)
	}
	return (micro*int64(report.HoursPerMonth) + 5000) / 10000, vms <= 0
}
