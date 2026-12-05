package perms

import "encoding/json"

// OCIRead is one group of Oracle Cloud reads the agent may make (spec 048). Verb and Resource are the two words of an IAM policy statement.
// Names checked on docs.oracle.com on 2026-11-28: the resource type optimizer-api-family and the Cloud Advisor operations
// (https://docs.oracle.com/en-us/iaas/Content/CloudAdvisor/Reference/cloudadvisorpolicyreference.htm,
// https://docs.oracle.com/en-us/iaas/Content/CloudAdvisor/Concepts/additional_required_permissions.htm).
type OCIRead struct {
	Group    string `json:"group"`
	Label    string `json:"label"`
	Verb     string `json:"verb"`
	Resource string `json:"resource"`
	Reason   string `json:"reason"`
}

// OCIReads is the one list the policy template (deploy/oci), the agent's daily test and the Settings page agree on. A test in deploy/oci keeps the
// template equal to it. Only the verb read, only on the Cloud Advisor family. Nothing reads a compute instance (GetInstance returns user data and
// SSH keys), and nothing reads a public IP: Oracle's table gives "inspect public-ips" no API, and listing one needs "read public-ips", which this
// first version does not ask for (no idle public IP check; Oracle's price list has no public IP item anyway).
var OCIReads = []OCIRead{
	{"advisor", "Cloud Advisor", "read", "optimizer-api-family", "Read the cost advice that Oracle already made: which resources it suggests to shrink, stop or delete, and Oracle's estimate of the saving. It needs about 7 days of data before it advises."},
}

// OCIJSON renders web/src/ocipermissions.json, which the dashboard page imports.
func OCIJSON() []byte {
	b, _ := json.MarshalIndent(OCIReads, "", "  ")
	return append(b, '\n')
}
