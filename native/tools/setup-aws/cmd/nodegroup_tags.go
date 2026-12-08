package cmd

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
)

const (
	kEKSTemplate = "launch template"
	kEKSFleet    = "EC2 fleet"
	// fleetIDTag is the tag EC2 puts on an instance an EC2 Fleet launched.
	fleetIDTag = "aws:ec2:fleet-id"
	// idChunk is how many IDs one Describe call gets.
	idChunk = 100
)

// ngResource is a launch template or an EC2 fleet that EKS or Auto Scaling
// made for a managed node group, with the tags it has now.
type ngResource struct {
	kind, id, name string
	tags           []ec2types.Tag
}

// nodegroupResources lists what EKS made for a managed node group and cannot
// be tagged at create time:
//
//   - the launch template its Auto Scaling group launches from. EKS copies
//     setup-aws's own template (the one DescribeNodegroup names) into
//     eks-<uuid>, with only the eks:cluster-name and eks:nodegroup-name tags,
//     so the group's template is read from the Auto Scaling group.
//   - the instant fleets of the group's instances at this moment (their
//     aws:ec2:fleet-id tag). An instant fleet is returned by DescribeFleets
//     only by ID, and Auto Scaling makes a new one on every scale-out.
func (r *clusterRun) nodegroupResources(ctx context.Context, ng *ekstypes.Nodegroup) ([]ngResource, error) {
	if ng.Resources == nil {
		return nil, nil
	}
	var names []string
	for _, a := range ng.Resources.AutoScalingGroups {
		names = append(names, aws.ToString(a.Name))
	}
	if len(names) == 0 {
		return nil, nil
	}
	out, err := r.c.ASG.DescribeAutoScalingGroups(ctx, &autoscaling.DescribeAutoScalingGroupsInput{AutoScalingGroupNames: names})
	if err != nil {
		return nil, fmt.Errorf("describe the Auto Scaling groups of node group %s: %w", aws.ToString(ng.NodegroupName), err)
	}
	var ltIDs, instances []string
	for _, a := range out.AutoScalingGroups {
		spec := a.LaunchTemplate
		if spec == nil && a.MixedInstancesPolicy != nil && a.MixedInstancesPolicy.LaunchTemplate != nil {
			spec = a.MixedInstancesPolicy.LaunchTemplate.LaunchTemplateSpecification
		}
		if spec != nil {
			if id := aws.ToString(spec.LaunchTemplateId); id != "" && !slices.Contains(ltIDs, id) {
				ltIDs = append(ltIDs, id)
			}
		}
		for _, i := range a.Instances {
			instances = append(instances, aws.ToString(i.InstanceId))
		}
	}
	var res []ngResource
	if len(ltIDs) > 0 {
		lts, err := r.c.EC2.DescribeLaunchTemplates(ctx, &ec2.DescribeLaunchTemplatesInput{LaunchTemplateIds: ltIDs})
		if err != nil {
			return nil, fmt.Errorf("describe the launch templates of node group %s: %w", aws.ToString(ng.NodegroupName), err)
		}
		for _, lt := range lts.LaunchTemplates {
			res = append(res, ngResource{kEKSTemplate, aws.ToString(lt.LaunchTemplateId), aws.ToString(lt.LaunchTemplateName), lt.Tags})
		}
	}
	var fleetIDs []string
	for c := range slices.Chunk(instances, idChunk) {
		is, err := r.c.EC2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: c})
		if err != nil {
			return nil, fmt.Errorf("describe the instances of node group %s: %w", aws.ToString(ng.NodegroupName), err)
		}
		for _, rv := range is.Reservations {
			for _, i := range rv.Instances {
				if f := ec2TagMap(i.Tags)[fleetIDTag]; f != "" && !slices.Contains(fleetIDs, f) {
					fleetIDs = append(fleetIDs, f)
				}
			}
		}
	}
	for c := range slices.Chunk(fleetIDs, idChunk) {
		fs, err := r.c.EC2.DescribeFleets(ctx, &ec2.DescribeFleetsInput{FleetIds: c})
		if err != nil {
			return nil, fmt.Errorf("describe the EC2 fleets of node group %s: %w", aws.ToString(ng.NodegroupName), err)
		}
		for _, f := range fs.Fleets {
			if s := string(f.FleetState); strings.HasPrefix(s, "deleted") || s == "failed" {
				continue
			}
			res = append(res, ngResource{kEKSFleet, aws.ToString(f.FleetId), "", f.Tags})
		}
	}
	return res, nil
}

// wantTags are the tags a node group's resources get: the deployment's, and
// the created-by tag only on a node group this tool created (not eksctl's).
func (r *clusterRun) wantTags(ng *ekstypes.Nodegroup) map[string]string {
	want := map[string]string{}
	for k, v := range r.tags {
		if k == CreatedByTagKey && ng.Tags[CreatedByTagKey] != CreatedByTagValue {
			continue
		}
		want[k] = v
	}
	return want
}

// missingTags are the keys of want that tags lack or hold with another value.
func missingTags(have []ec2types.Tag, want map[string]string) []string {
	cur := ec2TagMap(have)
	var miss []string
	for _, k := range sortedKeys(want) {
		if cur[k] != want[k] {
			miss = append(miss, k)
		}
	}
	return miss
}

// tagNodegroupResources gives the launch template and the fleets EKS made
// for the node group the deployment's tags (the same shape as
// tagVPCInterfaces). AWS refusing a tag is a warning here, not an error:
// checkNodegroupTags, which runs next, fails and names what is still bare.
func (r *clusterRun) tagNodegroupResources(ctx context.Context, ng *ekstypes.Nodegroup) error {
	res, err := r.nodegroupResources(ctx, ng)
	if err != nil {
		return err
	}
	want := r.wantTags(ng)
	for _, x := range res {
		if len(missingTags(x.tags, want)) == 0 {
			continue
		}
		err := r.ensureTags(ctx, x.kind+" of node group "+aws.ToString(ng.NodegroupName), x.id, x.tags, want)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			slog.Warn("AWS refused to tag a resource EKS made for a node group", "resource", x.label(), "reason", err.Error())
		}
	}
	return nil
}

func (x ngResource) label() string {
	if x.name != "" {
		return x.kind + " " + x.name + " (" + x.id + ")"
	}
	return x.kind + " " + x.id
}

// checkNodegroupTags reads the launch templates and fleets of the node groups
// again and fails, naming each one, when any still lacks a tag. It runs at the
// end of create cluster, after the tagging pass, so a tag AWS refused (for
// instance a missing ec2:CreateTags permission on launch-template or fleet)
// is an error with the resource's ID, and the cost enforcement never finds it
// by surprise. It covers what exists when it runs: a scale-out later makes a
// new fleet, which the next create cluster tags and checks.
func (r *clusterRun) checkNodegroupTags(ctx context.Context, ngs []*ekstypes.Nodegroup) error {
	var bad []string
	for _, ng := range ngs {
		res, err := r.nodegroupResources(ctx, ng)
		if err != nil {
			return err
		}
		want := r.wantTags(ng)
		for _, x := range res {
			if m := missingTags(x.tags, want); len(m) > 0 {
				bad = append(bad, fmt.Sprintf("%s of node group %s lacks the tag(s) %s", x.label(), aws.ToString(ng.NodegroupName), strings.Join(m, ", ")))
			}
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("EKS made resources for the node groups that still lack the deployment's tags, so the cost enforcement can delete them:\n  %s\ngive the principal that runs this ec2:CreateTags on launch-template and fleet resources, then run create cluster again", strings.Join(bad, "\n  "))
	}
	return nil
}
