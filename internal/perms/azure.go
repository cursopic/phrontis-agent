package perms

import "encoding/json"

// AzureRead is one group of Azure reads the agent may make, and the role actions that group needs (spec 048).
// Each action was checked on learn.microsoft.com on 2026-11-28
// (https://learn.microsoft.com/en-us/azure/role-based-access-control/permissions/management-and-governance, .../compute, .../networking).
type AzureRead struct {
	Group   string   `json:"group"`
	Label   string   `json:"label"`
	Actions []string `json:"actions"`
	Reason  string   `json:"reason"`
}

// AzureReads is the one list the template (deploy/azure), the agent's daily test and the Settings page agree on. A test in deploy/azure keeps
// the template equal to it. No action is a wildcard.
var AzureReads = []AzureRead{
	{"advisor", "Azure Advisor", []string{"Microsoft.Advisor/recommendations/read"}, "Read the cost advice that Azure already made. Advisor works out its savings at retail prices."},
	{"disks", "Managed disks", []string{"Microsoft.Compute/disks/read"}, "Find disks that no machine uses. Only the id, size, type and state are used."},
	{"public-ips", "Public IP addresses", []string{"Microsoft.Network/publicIPAddresses/read"}, "Find addresses that nothing uses. Only the id, type and state are used."},
	{"network-interfaces", "Network interfaces", []string{"Microsoft.Network/networkInterfaces/read"}, "Check that the agent can see network resources. Nothing from them is sent."},
	{"virtual-machines", "Virtual machines", []string{"Microsoft.Compute/virtualMachines/read"}, "Check that the agent can see machines. Nothing from them is sent: not tags, not names, not settings."},
}

// AzureJSON renders web/src/azurepermissions.json, which the dashboard page imports.
func AzureJSON() []byte {
	b, _ := json.MarshalIndent(AzureReads, "", "  ")
	return append(b, '\n')
}
