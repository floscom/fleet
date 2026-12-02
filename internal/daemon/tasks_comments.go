package daemon

import (
	"context"
	"errors"
	"time"

	"fleet/internal/tasks"
)

// taskCommentLease is the lease of a message of the comments queue: it is
// handled at once.
var taskCommentLease = 5 * time.Minute

// receiveComments takes the messages of ts's comments queue (Rome: a pull
// webhook of comment.created events, comments_webhook) until ctx ends,
// and queues each comment people wrote on a ticket for the session working
// it, when its project passes comments to sessions. Comments on tickets
// no session works are dropped. Each message is acknowledged once looked
// at: comments are news, not work to keep.
func (t *taskManager) receiveComments(ctx context.Context, ts *taskSource, cr tasks.CommentReceiver) {
	name := ts.conf().SourceName()
	queue := ts.conf().CommentsWebhook
	log := t.d.log.With("source", name, "queue", queue)
	wait, failing := taskRetry, ""
	for ctx.Err() == nil {
		began := time.Now()
		msgs, err := cr.ReceiveComments(ctx, queue, 10, taskWait, taskCommentLease)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			d := wait
			var re *tasks.RetryError
			switch {
			case errors.Is(err, tasks.ErrAuth):
				d = taskAuthRetry
			case errors.As(err, &re):
				d = re.After
			default:
				wait = min(wait*2, taskRetryMax)
			}
			if failing != err.Error() {
				log.Warn("receiving comments failed", "err", err, "retry_in", d)
				failing = err.Error()
			}
			t.sleep(ctx, ts, d)
			continue
		}
		if failing != "" {
			log.Info("receives comments again")
		}
		wait, failing = taskRetry, ""
		for _, m := range msgs {
			t.takeComments(ts, m)
			if err := cr.AckComments(ctx, queue, m.Handle); err != nil && !errors.Is(err, tasks.ErrGone) {
				log.Warn("acknowledging a comments message failed", "message", m.ID, "err", err)
			}
		}
		if len(msgs) == 0 && time.Since(began) < taskPollMin {
			t.sleep(ctx, ts, taskPollMin)
		}
	}
}

// takeComments queues the comments of m for the sessions working their
// tickets.
func (t *taskManager) takeComments(ts *taskSource, m tasks.Message) {
	name := ts.conf().SourceName()
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.state.Sources[name]
	changed := false
	for _, ev := range m.Events {
		if ev.Kind != tasks.Comment || seenLocked(st, ev.ID) {
			continue
		}
		markSeenLocked(st, ev.ID)
		changed = true
		if !commentsOnLocked(ts, ev.Project) {
			continue
		}
		id := t.d.agents.taskAgent(name, ev.Issue)
		if id == "" {
			continue
		}
		elog := t.d.log.With("source", name, "issue", ev.Issue, "agent", id)
		if err := t.d.agents.queueTaskNews(id, tasks.CommentMessage(ts.src, ev)); err != nil {
			elog.Warn("could not queue a comment for the session working its ticket", "err", err)
		} else {
			elog.Info("queued a comment for the session working its ticket")
		}
	}
	if changed {
		t.saveLocked()
	}
}
