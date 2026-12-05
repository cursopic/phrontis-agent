package perms

import "encoding/json"

// AWSRead is one group of AWS reads the agent may make, and the IAM actions that group needs (spec 046).
// Group ids are the ones the agent reports in its daily test, so the server and the web know them too.
type AWSRead struct {
	Group    string   `json:"group"`
	Label    string   `json:"label"`
	Actions  []string `json:"actions"`
	Optional bool     `json:"optional,omitempty"` // off unless the customer turns it on in the template
	Reason   string   `json:"reason"`
}

// AWSReads is the one list the CloudFormation template (deploy/aws), the agent's test and the Settings page agree on.
// A test in deploy/aws keeps the template equal to it. No action is a wildcard.
var AWSReads = []AWSRead{
	{"ec2-instances", "EC2 instances", []string{"ec2:DescribeInstances"}, false, "Find instances that sit idle."},
	{"ec2-volumes", "EBS volumes", []string{"ec2:DescribeVolumes"}, false, "Find volumes that nothing uses."},
	{"ec2-snapshots", "EBS snapshots", []string{"ec2:DescribeSnapshots"}, false, "Find old snapshots. Only your own are asked for."},
	{"ec2-addresses", "Elastic IPs", []string{"ec2:DescribeAddresses"}, false, "Find addresses that nothing uses."},
	{"ec2-nat-gateways", "NAT gateways", []string{"ec2:DescribeNatGateways"}, false, "Find gateways that carry no traffic."},
	{"ec2-images", "Machine images", []string{"ec2:DescribeImages"}, false, "Find images that nothing launches. Only your own are asked for."},
	{"rds", "RDS databases", []string{"rds:DescribeDBInstances"}, false, "Find databases that nothing connects to."},
	{"elbv2", "Load balancers", []string{"elasticloadbalancing:DescribeLoadBalancers", "elasticloadbalancing:DescribeTargetGroups", "elasticloadbalancing:DescribeTargetHealth"}, false, "Find load balancers with no healthy target."},
	{"cloudwatch", "CloudWatch metrics", []string{"cloudwatch:GetMetricData"}, false,
		"Measure use. IAM cannot limit this right to one resource: the agent asks only for AWS/EC2, AWS/EBS, AWS/RDS, AWS/NATGateway, AWS/ApplicationELB and AWS/NetworkELB, but the right itself is wider than that."},
	{"cost-optimization-hub", "Cost Optimization Hub", []string{"cost-optimization-hub:ListRecommendations", "cost-optimization-hub:GetRecommendation"}, false,
		"Read the savings that AWS already found. You must turn the Hub on in your account."},
	{"compute-optimizer", "Compute Optimizer", []string{"compute-optimizer:GetEC2InstanceRecommendations", "compute-optimizer:GetEBSVolumeRecommendations",
		"compute-optimizer:GetRDSDatabaseRecommendations", "compute-optimizer:GetRecommendationSummaries"}, false, "Read the right-sizing advice that AWS already made."},
	{"cost-explorer", "Cost Explorer", []string{"ce:GetCostAndUsage", "ce:GetSavingsPlansPurchaseRecommendation"}, true,
		"This is the bill of the whole account. AWS charges $0.01 per call, and the agent calls at most once a day. It sends only totals."},
	{"cost-anomalies", "Cost anomalies", []string{"ce:GetAnomalies"}, true,
		"Read the cost anomalies that AWS already found. The agent calls at most 5 times a day, and AWS may charge up to $0.01 per call. You need an anomaly monitor in AWS Cost Anomaly Detection."},
}

// AWSJSON renders web/src/awspermissions.json, which the dashboard page imports.
func AWSJSON() []byte {
	b, _ := json.MarshalIndent(AWSReads, "", "  ")
	return append(b, '\n')
}
