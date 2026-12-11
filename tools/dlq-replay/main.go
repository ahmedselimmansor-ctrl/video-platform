// Command dlq-replay moves messages from a dead-letter topic back onto the
// topic they failed on.
//
// A message in a DLQ is a bug, not a retry: something about it could not be
// processed after five attempts. Once the cause is fixed, replaying is safe
// because every consumer in the platform is idempotent — see
// docs/01-system-design.md#idempotency-retry-exponential-backoff.
//
//	# See what is waiting, without consuming it
//	dlq-replay -project video-platform-prod -topic video.transcoded -inspect
//
//	# Replay everything, after the fix is deployed
//	dlq-replay -project video-platform-prod -topic video.transcoded
//
//	# Replay one video's messages only
//	dlq-replay -project video-platform-prod -topic video.transcoded -filter 9a2b-...
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"cloud.google.com/go/pubsub"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		projectID = flag.String("project", os.Getenv("GCP_PROJECT_ID"), "GCP project ID")
		topicName = flag.String("topic", "", "Topic to replay onto, e.g. video.transcoded")
		filter    = flag.String("filter", "", "Only replay messages whose payload contains this substring")
		limit     = flag.Int("limit", 0, "Stop after this many messages (0 = no limit)")
		inspect   = flag.Bool("inspect", false, "Print messages without replaying or acking them")
		timeout   = flag.Duration("timeout", 60*time.Second, "Stop after this long with no new messages")
	)
	flag.Parse()

	if *projectID == "" {
		return errors.New("-project is required (or set GCP_PROJECT_ID)")
	}
	if *topicName == "" {
		return errors.New("-topic is required")
	}

	// Signals so a long replay can be stopped cleanly: an interrupted replay
	// leaves un-acked messages in the DLQ, which is the safe outcome.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	client, err := pubsub.NewClient(ctx, *projectID)
	if err != nil {
		return fmt.Errorf("create pubsub client: %w", err)
	}
	defer client.Close()

	dlqSub := client.Subscription(*topicName + ".dlq-sub")
	target := client.Topic(*topicName)
	defer target.Stop()

	// One at a time. This is an operator tool run during an incident, and
	// ordering plus legible output matters far more than throughput.
	dlqSub.ReceiveSettings.MaxOutstandingMessages = 1
	dlqSub.ReceiveSettings.NumGoroutines = 1

	var (
		mu       sync.Mutex
		replayed int
		skipped  int
	)

	// Receive blocks until the context ends, so an idle timer is what stops us
	// once the backlog is drained.
	idleCtx, cancelIdle := context.WithCancel(ctx)
	defer cancelIdle()

	idle := time.AfterFunc(*timeout, cancelIdle)
	defer idle.Stop()

	err = dlqSub.Receive(idleCtx, func(msgCtx context.Context, msg *pubsub.Message) {
		idle.Reset(*timeout)

		mu.Lock()
		defer mu.Unlock()

		if *limit > 0 && replayed >= *limit {
			// Nack so it stays in the DLQ for the next run.
			msg.Nack()
			cancelIdle()
			return
		}

		payload := string(msg.Data)
		if *filter != "" && !strings.Contains(payload, *filter) {
			msg.Nack()
			skipped++
			return
		}

		if *inspect {
			fmt.Printf("--- %s (published %s, %d delivery attempts)\n%s\n",
				msg.ID, msg.PublishTime.Format(time.RFC3339), deliveryAttempt(msg), prettify(payload))
			// Nack: inspecting must not consume the backlog, or a dry run
			// destroys the thing it was meant to examine.
			msg.Nack()
			skipped++
			return
		}

		result := target.Publish(msgCtx, &pubsub.Message{
			Data:        msg.Data,
			Attributes:  msg.Attributes,
			OrderingKey: msg.OrderingKey,
		})

		// Block on the publish before acking. Acking first would drop the
		// message if the publish then failed — turning a recoverable backlog
		// into data loss, during an incident.
		if _, err := result.Get(msgCtx); err != nil {
			fmt.Fprintf(os.Stderr, "publish %s failed, leaving it in the DLQ: %v\n", msg.ID, err)
			msg.Nack()
			return
		}

		msg.Ack()
		replayed++
		fmt.Printf("replayed %s\n", msg.ID)
	})

	if err != nil && !errors.Is(err, context.Canceled) {
		return fmt.Errorf("receive from %s.dlq-sub: %w", *topicName, err)
	}

	mu.Lock()
	defer mu.Unlock()

	if *inspect {
		fmt.Printf("\ninspected %d messages; none were consumed\n", skipped)
	} else {
		fmt.Printf("\nreplayed %d messages onto %s (%d skipped by filter)\n", replayed, *topicName, skipped)
	}
	return nil
}

func deliveryAttempt(msg *pubsub.Message) int {
	if msg.DeliveryAttempt == nil {
		return 0
	}
	return *msg.DeliveryAttempt
}

// prettify re-indents JSON so an operator can read it. Non-JSON payloads are
// printed as-is rather than mangled.
func prettify(payload string) string {
	var parsed any
	if err := json.Unmarshal([]byte(payload), &parsed); err != nil {
		return payload
	}
	formatted, err := json.MarshalIndent(parsed, "", "  ")
	if err != nil {
		return payload
	}
	return string(formatted)
}
