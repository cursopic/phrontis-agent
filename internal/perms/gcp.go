package perms

import "encoding/json"

// GCPRead is one group of Google Cloud reads the agent may make (spec 048). Role is a predefined IAM role that covers the group;
// Permissions are the permissions of the custom role. Names checked on docs.cloud.google.com on 2026-11-28
// (https://docs.cloud.google.com/recommender/docs/reference/rest/v1/projects.locations.recommenders.recommendations/list).
type GCPRead struct {
	Group       string   `json:"group"`
	Label       string   `json:"label"`
	Role        string   `json:"role,omitempty"`
	Permissions []string `json:"permissions,omitempty"`
	Optional    bool     `json:"optional,omitempty"` // off unless the customer turns it on (setup.sh NAT_CHECK=1 and the chart's cloud.gcp.natCheck)
	Reason      string   `json:"reason"`
}

// GCPReads is the one list the setup script (deploy/gcp), the agent's daily test and the Settings page agree on. A test in deploy/gcp keeps the
// role file equal to it. No permission is a wildcard; no group reads a virtual machine (its metadata can hold secrets).
var GCPReads = []GCPRead{
	{Group: "recommender", Label: "Recommender", Role: "roles/recommender.viewer", Reason: "Read the cost advice that Google already made: idle VMs, disks, addresses and images, machine types, Cloud SQL and commitments. The free quota is 100 reads a day for the whole Google organization, so the agent reads once a day."},
	{Group: "disks", Label: "Persistent disks", Permissions: []string{"compute.disks.list"}, Reason: "Find the zones that hold disks, to know where to ask Recommender. Only the zone names are used."},
	{Group: "addresses", Label: "IP addresses", Permissions: []string{"compute.addresses.list"}, Reason: "Find the regions that hold reserved addresses, to know where to ask Recommender. Only the region names are used."},
	{Group: "routers", Label: "Cloud Routers", Permissions: []string{"compute.routers.list", "compute.routers.get"}, Reason: "Check that the agent can see Cloud NAT routers. Nothing from them is sent."},
	{Group: "regions", Label: "Regions", Permissions: []string{"compute.regions.list"}, Reason: "Check that the agent can see the region list. Nothing is sent."},
	{Group: "zones", Label: "Zones", Permissions: []string{"compute.zones.list"}, Reason: "Check that the agent can see the zone list. Nothing is sent."},
	{Group: "monitoring", Label: "Cloud NAT traffic", Permissions: []string{"monitoring.timeSeries.list"}, Optional: true,
		Reason: "Find Cloud NAT gateways that carried no traffic for 14 days. This right reads all metrics of the project and IAM cannot narrow it: the agent asks only for router.googleapis.com/nat/sent_bytes_count and received_bytes_count, but the right itself is wider than that. Off by default."},
}

// GCPJSON renders web/src/gcppermissions.json, which the dashboard page imports.
func GCPJSON() []byte {
	b, _ := json.MarshalIndent(GCPReads, "", "  ")
	return append(b, '\n')
}

// GCPCustomPermissions is the permission list of the custom role, in the order of GCPReads: phrontis-role.yaml without the optional reads,
// phrontis-role-nat.yaml (setup.sh with NAT_CHECK=1) with them.
func GCPCustomPermissions(optional bool) (out []string) {
	for _, r := range GCPReads {
		if !r.Optional || optional {
			out = append(out, r.Permissions...)
		}
	}
	return out
}
