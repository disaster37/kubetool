package cmd

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/disaster37/kubetool/v1.32/kubetool"
	log "github.com/sirupsen/logrus"
	"github.com/urfave/cli/v2"
)

// SetDowntime permit to put node on downtime
// It will look all pod running on node. For each, it try to retrieve some pre-job to execuste from configmap patchmanagement.
// Exit 0: all work fine
// Exit 1: Somethink wrong, we need to skip node
// Exit 2: Somethink wrong, we need to stop patchmanagement because of node is broken
func SetDowntime(c *cli.Context) error {
	cmd, err := newCmd(c)
	if err != nil {
		log.Errorf("Can't connect on kubernetes: %s", err.Error())
		os.Exit(1)
	}

	ctx, cancelFunc := getContext(c)
	if cancelFunc != nil {
		defer cancelFunc()
	}

	nodeName := c.String("node-name")
	retryOnDrainFailed := c.Bool("retry-on-drain-failed")
	nbRetry := c.Int("number-retry")
	globalTimeout := c.Duration("timeout")
	drainTimeout := c.Duration("drain-timeout")

	// 0 means "no global timeout" (see getContext), so skip the check.
	if globalTimeout > 0 && globalTimeout < drainTimeout*time.Duration(nbRetry) {
		return fmt.Errorf(
			"global timeout (%s) must be greater than or equal to drain-timeout (%s) x number-retry (%d)",
			globalTimeout, drainTimeout, nbRetry,
		)
	}

	err = setDowntime(ctx, cmd, nodeName, drainTimeout, retryOnDrainFailed, nbRetry)
	if err != nil {
		log.Error(err.Error())

		// Use ctx without timeout.
		ctx := c.Context

		if kubetool.IsRescueUncordon(err) {
			err = cmd.Uncordon(ctx, nodeName)
			if err != nil {
				// Rescue failed
				log.Errorf("Error when try to uncordon node %s on rescue step", nodeName)
				log.Error(err.Error())
				os.Exit(2)
			}

			log.Warningf("Node %s successfully uncordonned in rescue step", nodeName)
			os.Exit(1)
		} else if kubetool.IsRescuePostJob(err) {
			err = unsetDowntime(ctx, cmd, nodeName)
			if err != nil {
				// Rescue failed
				log.Errorf("Error when try to uncordon node %s and lauch post job on rescue step", nodeName)
				log.Error(err.Error())
				os.Exit(2)
			}

			log.Warningf("Node %s successfully uncordonned and post job lauch in rescue step", nodeName)
			os.Exit(1)
		} else {
			os.Exit(2)
		}
	}

	return nil
}

// UnsetDowntime permit to lauch some step after enable node
func UnsetDowntime(c *cli.Context) error {
	cmd, err := newCmd(c)
	if err != nil {
		log.Errorf("Can't connect on kubernetes: %s", err.Error())
		os.Exit(2)
	}

	ctx, cancelFunc := getContext(c)
	if cancelFunc != nil {
		defer cancelFunc()
	}

	nodeName := c.String("node-name")

	err = unsetDowntime(ctx, cmd, nodeName)
	if err != nil {
		return err
	}

	return nil
}

// retry params permit to mitigeate when patch master node, the time the LB switch to another master node
func setDowntime(ctx context.Context, cmd *kubetool.Kubetool, nodeName string, drainTimeout time.Duration, retryDrainOnFailed bool, nbRetry int) (err error) {
	// check the node status
	isOk, err := cmd.NodeOk(ctx, nodeName)
	if err != nil {
		log.Errorf("Error when check the node state for %s", nodeName)
		return err
	}
	if !isOk {
		log.Errorf("Node %s is not on ready state", nodeName)
		return kubetool.NewErrNodeNotReady(nodeName)
	}

	// Cordon node
	err = cmd.Cordon(ctx, nodeName)
	if err != nil {
		log.Errorf("Error when cordon node %s", nodeName)
		return kubetool.NewRescueUncordonError(err)
	}

	// List all namespace and lauch pre-job if needed
	namespaces, err := cmd.NamespacesPodsOnNode(ctx, nodeName)
	if err != nil {
		log.Errorf("Error when get all namespace for node %s", nodeName)
		return kubetool.NewRescueUncordonError(err)
	}
	for _, namespace := range namespaces {
		jobSpec, err := cmd.GetJobSpec(ctx, namespace)
		if err != nil {
			log.Errorf("Error when try to get pre-job script on %s", namespace)
			return kubetool.NewRescueUncordonError(err)
		}
		if jobSpec != nil && jobSpec.PreJob != "" {
			log.Infof("Pre script found on %s, running it...", namespace)

			// Run job
			err = cmd.RunJob(ctx, namespace, "pre-job", jobSpec.PreJob, jobSpec.Image, jobSpec.SecretNames, nodeName)
			if err != nil {
				log.Errorf("Error when run pre-job for %s", namespace)
				return kubetool.NewRescuePostJobError(err)
			}

			log.Infof("Run pre-job successfully for %s", namespace)
		}
	}

	// Drain node
	if retryDrainOnFailed {
		currentRetry := 0
		for currentRetry < nbRetry {
			err = cmd.Drain(ctx, nodeName, drainTimeout)
			if err != nil {
				log.Errorf("Error when drain node %s, retry in few seconds ...\n%s", nodeName, err.Error())
				time.Sleep(10 * time.Second)
				currentRetry++
			} else {
				break
			}
		}
		if err != nil {
			log.Errorf("Error when drain node %s\n%s", nodeName, err.Error())
			return kubetool.NewRescuePostJobError(err)
		}

	} else {
		err = cmd.Drain(ctx, nodeName, drainTimeout)
		if err != nil {
			log.Errorf("Error when drain node %s\n%s", nodeName, err.Error())
			return kubetool.NewRescuePostJobError(err)
		}
	}

	log.Infof("Node %s is ready to be patched", nodeName)

	return nil
}

func unsetDowntime(ctx context.Context, cmd *kubetool.Kubetool, nodeName string) (err error) {
	// wait node to be ready
	for {
		isOk, err := cmd.NodeOk(ctx, nodeName)
		if err != nil {
			log.Errorf("Error when get state of node %s: %s", nodeName, err.Error())
			return err
		}
		if !isOk {
			log.Infof("Node %s is not on ready state, we wait ...", nodeName)
			time.Sleep(10 * time.Second)
		} else {
			log.Debugf("Node %s is ready", nodeName)
			break
		}
	}

	// Uncordon the node
	err = cmd.Uncordon(ctx, nodeName)
	if err != nil {
		log.Errorf("Error when uncordon node %s: %s", nodeName, err.Error())
		return err
	}

	// Sleep and wait pods
	time.Sleep(30 * time.Second)

	// List all namespace and lauch post-job if needed
	namespaces, err := cmd.NamespacesPodsOnNode(ctx, nodeName)
	if err != nil {
		log.Errorf("Error when get all namespace for node %s: %s", nodeName, err.Error())
		return err
	}
	for _, namespace := range namespaces {
		jobSpec, err := cmd.GetJobSpec(ctx, namespace)
		if err != nil {
			log.Errorf("Error when try to get post-job script on %s: %s", namespace, err.Error())
			return err
		}
		if jobSpec != nil && jobSpec.PostJob != "" {
			log.Infof("Post script found on %s, running it...", namespace)

			// Run job
			err = cmd.RunJob(ctx, namespace, "post-job", jobSpec.PostJob, jobSpec.Image, jobSpec.SecretNames, nodeName)
			if err != nil {
				log.Errorf("Error when run post-job for %s: %s", namespace, err.Error())
				return err
			}

			log.Infof("Run post-job successfully for %s", namespace)
		}
	}

	err = cmd.WaitPodsOnNode(ctx, nodeName)
	if err != nil {
		log.Errorf("Error when wait pods to be started on node %s: %s", nodeName, err.Error())
		return err
	}

	log.Infof("Node %s successfully cordonned", nodeName)

	return nil
}
