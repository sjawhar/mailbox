package tui

import (
	"errors"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/sjawhar/mailbox/internal/auth"
	"github.com/sjawhar/mailbox/internal/gmail"
	"github.com/sjawhar/mailbox/internal/render"
	"github.com/sjawhar/mailbox/internal/send"
)

var errNoReplyTarget = errors.New("thread has no messages to reply to")

type replyModel struct {
	threadID string
	target   *gmail.Message
	envelope *send.Envelope
}

type pendingSend struct {
	mime     []byte
	threadID string
	retried  bool
}

type pendingDraft struct {
	mime     []byte
	threadID string
	retried  bool
}

func (m app) openReply() (tea.Model, tea.Cmd) {
	if m.editorBlocked() {
		return m, nil
	}
	if m.thread.thread == nil {
		m.surfaceError(errNoReplyTarget)
		return m, nil
	}
	if len(m.ctx.self) == 0 {
		request := m.beginLoading(selfOperation)
		return m, m.loadingCmd(getSelfCmd(request))
	}

	target := gmail.LatestMessage(m.thread.thread)
	if target == nil {
		m.surfaceError(errNoReplyTarget)
		return m, nil
	}
	envelope, refusal := m.deriveReply(target, m.thread.thread.ID)
	if refusal != nil {
		m.surfaceReplyRefusal(refusal)
		return m, nil
	}
	return m.startEditor(envelope, composeState{
		mode:     send.ModeReply,
		threadID: m.thread.thread.ID,
		target:   target,
	})
}

func (m app) deriveReply(target *gmail.Message, threadID string) (*send.Envelope, *send.Refusal) {
	envelope, refusal := send.DeriveEnvelope(m.replyRequest(target, ""))
	return finishReplyEnvelope(target, threadID, envelope, refusal)
}

func (m app) resolveReply(target *gmail.Message, threadID, body string) (*send.Envelope, *send.Refusal) {
	envelope, refusal := send.Resolve(m.replyRequest(target, body))
	return finishReplyEnvelope(target, threadID, envelope, refusal)
}

func (m app) replyRequest(target *gmail.Message, body string) send.Request {
	return send.Request{
		Mode:   send.ModeReply,
		Body:   body,
		Self:   m.ctx.self,
		Target: send.NewTargetHeaders(target),
	}
}

func finishReplyEnvelope(target *gmail.Message, threadID string, envelope *send.Envelope, refusal *send.Refusal) (*send.Envelope, *send.Refusal) {
	if refusal != nil {
		return nil, refusal
	}
	envelope.ThreadID = threadID
	envelope.TargetMessageID = target.ID
	return envelope, nil
}

func (m *app) surfaceReplyRefusal(refusal *send.Refusal) {
	var output strings.Builder
	send.RenderRefusalText(&output, refusal)
	line, _, _ := strings.Cut(output.String(), "\n")
	m.status = render.SanitizeTerminal(line)
	m.statusError = true
}

func (m app) replyConfirmScreen() string {
	help := "y send · esc back"
	if m.abandonPrompt {
		help = "abandon? d discard · s save to Gmail drafts · e keep editing · esc/enter discard"
	}
	envelope := m.reply.envelope
	if envelope == nil {
		envelope = m.unlockReply
	}
	return strings.Join([]string{
		titleStyle.Render("Confirm send"),
		replyEnvelopeText(m.account, envelope),
		helpStyle.Render(help),
		m.statusView(),
	}, "\n")
}

func replyEnvelopeText(account string, envelope *send.Envelope) string {
	var output strings.Builder
	send.RenderText(&output, account, envelope, 0)
	return render.SanitizeTerminal(output.String())
}

func (m app) sendInFlight() bool { return m.pendingSend != nil }

func (m app) replyConfirmBlocked() bool {
	return m.unlocking || m.pending != nil || m.sendInFlight() || m.pendingDraft != nil
}

func (m app) replyReturnView() viewState {
	if m.reply.envelope != nil && m.reply.envelope.Mode == send.ModeCompose {
		return listView
	}
	return threadView
}

func (m *app) clearReplyFlow() {
	m.pendingSend = nil
	m.pendingDraft = nil
	m.reply = replyModel{}
	m.composeState = composeState{}
	m.abandonPrompt = false
}

func (m *app) deferReplyTeardown(view viewState) {
	if m.unlockReply == nil && m.reply.envelope != nil {
		m.unlockReply = m.reply.envelope
		m.unlockReplyView = view
	}
	m.clearReplyFlow()
}

func (m *app) finishDeferredReply() {
	if m.unlockReply == nil {
		return
	}
	m.unlockReply = nil
	if m.view == replyConfirmView {
		m.view = m.unlockReplyView
	}
}

func (m app) updateReplyConfirmKey(message tea.KeyMsg) (tea.Model, tea.Cmd) {
	value := message.String()
	if m.sendInFlight() && value != "esc" {
		return m, nil
	}
	switch value {
	case "esc":
		if m.unlocking && m.unlockClass == auth.ClassSend && m.sendInFlight() {
			m.abandonUnlock()
		}
		if m.sendInFlight() {
			return m, nil
		}
		if m.abandonPrompt {
			return m.discardComposed()
		}
		m.abandonPrompt = true
		m.clearStatus()
		return m, nil
	case "enter", "d":
		if m.abandonPrompt {
			return m.discardComposed()
		}
		return m, nil
	case "s":
		if !m.abandonPrompt || m.replyConfirmBlocked() {
			return m, nil
		}
		outbound, refusal, err := send.FinalizeOutbound(m.reply.envelope, nil)
		if err != nil {
			m.surfaceError(err)
			return m, nil
		}
		if refusal != nil {
			m.surfaceReplyRefusal(refusal)
			return m, nil
		}
		m.abandonPrompt = false
		m.pendingDraft = &pendingDraft{mime: outbound.MIME, threadID: m.reply.threadID}
		return m.startClassUnlock(auth.ClassWrite)
	case "e":
		if !m.abandonPrompt {
			return m, nil
		}
		m.abandonPrompt = false
		return m.startEditor(m.reply.envelope, m.composeState)
	case keyConfirmSend:
		if m.abandonPrompt || m.replyConfirmBlocked() {
			return m, nil
		}
		outbound, refusal, err := send.FinalizeOutbound(m.reply.envelope, nil)
		if err != nil {
			m.surfaceError(err)
			return m, nil
		}
		if refusal != nil {
			m.surfaceReplyRefusal(refusal)
			return m, nil
		}
		m.pendingSend = &pendingSend{mime: outbound.MIME, threadID: m.reply.threadID}
		return m.startClassUnlock(auth.ClassSend)
	default:
		return m, nil
	}
}

func (m app) discardComposed() (tea.Model, tea.Cmd) {
	m.view = m.replyReturnView()
	m.clearReplyFlow()
	m.clearStatus()
	return m, nil
}
