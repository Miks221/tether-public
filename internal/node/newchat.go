package node

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/cursor/launch"
	"github.com/Miks221/tether-public/internal/cursor/molten"
	"github.com/Miks221/tether-public/internal/protocol"
)

const defaultNewChatDelay = 2 * time.Second

func (n *Node) registerNewChat() {
	n.Handle(string(capability.ConversationNew), n.conversationNew)
}

// conversationNew opens a new chat with a prompt. Through the patch bridge
// an agent window starts a new agent (in the workspace, when given) and
// sends the prompt, with no dialog; without one, a classic window that has
// the folder open presses New Agent. No folder is ever opened in a window
// of its own. Where the bridge did not act it falls back to Cursor's prompt
// deeplink, and Cursor shows its own confirmation dialog before the chat is
// created; a Cursor that is not running is started first and its agent
// window tried. Once a window has pressed New Agent, a prompt that did not
// go out is reported as unavailable instead: the deeplink's dialog would
// land on top of the half-made chat. A chat with a model is made by an
// agent window only: the deeplink cannot carry one.
func (n *Node) conversationNew(ctx context.Context, caller Caller, args json.RawMessage) (any, error) {
	var a struct {
		Workspace   string   `json:"workspace"`
		Prompt      string   `json:"prompt"`
		Model       string   `json:"model"`
		Effort      string   `json:"effort"`
		Fast        *bool    `json:"fast,omitempty"`
		Attachments []string `json:"attachments,omitempty"`
		From        string   `json:"from,omitempty"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if strings.TrimSpace(a.Prompt) == "" || !utf8.ValidString(a.Prompt) || len(a.Prompt) > maxPrompt {
		return nil, protocol.NewError(protocol.CodeBadRequest, "prompt required (at most 64 KiB)")
	}
	from, err := n.parseOrigin(caller, a.From)
	if err != nil {
		return nil, err
	}
	switch n.recognizeMolten().Surface() {
	case molten.SurfaceMolten, molten.SurfaceMoltenHint:
		return n.moltenNewChat(withOrigin(ctx, from), caller, a.Workspace, a.Prompt, a.Model, a.Effort, a.Fast, a.Attachments)
	}
	if err := n.checkSendModel(caller, a.Model, a.Effort, a.Fast); err != nil {
		return nil, err
	}
	pics, err := n.sendPictures(caller, hostCursor, a.Attachments)
	if err != nil {
		return nil, err
	}
	if len(pics) > 0 && !n.cursorTakesPictures() {
		return nil, attachRefused("Cursor")
	}
	images := bridgeImages(pics)
	// the deeplink carries neither a model nor pictures
	named := a.Model != "" || a.Effort != "" || a.Fast != nil || len(images) > 0
	noDeeplink := protocol.NewError(protocol.CodeUnavailable, "new chat with a model or pictures needs a connected Cursor agent window; nothing was sent")
	name := ""
	if a.Workspace != "" {
		if err := launch.CheckOpenPath(a.Workspace); err != nil || !isDir(a.Workspace) {
			return nil, protocol.NewError(protocol.CodeBadRequest, "workspace must be an existing absolute local folder")
		}
		name = workspaceName(a.Workspace)
	}
	made := n.pendOrigin(hostCursor, from)
	defer made.end()
	created := func(conv string) (any, error) {
		// the bridge sends the first message as it creates the chat: cards
		// that came meanwhile waited on pendOrigin for this
		made.keep(conv, a.Workspace)
		n.log.Info("new chat created", "via", "bridge", "workspace", name, "prompt_bytes", len(a.Prompt), "pictures", len(images))
		return map[string]any{"opened": true, "conversation": conv}, nil
	}
	conv, ok, err := n.newChatViaBridge(ctx, a.Workspace, a.Prompt, a.Model, a.Effort, a.Fast, images)
	if err != nil {
		return nil, err
	}
	if ok {
		return created(conv)
	}
	if !n.moltenDeeplinkOK() {
		return nil, protocol.NewError(protocol.CodeUnavailable, "a new chat needs a connected Cursor window; nothing was sent")
	}
	if named && n.br.Connected() {
		return nil, noDeeplink
	}
	link, err := launch.PromptDeeplink(a.Prompt, name)
	if errors.Is(err, launch.ErrPromptTooLong) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "prompt too long for a Cursor deeplink (10,000 characters once URL-encoded)")
	}
	if err != nil {
		return nil, protocol.NewError(protocol.CodeBadRequest, "%v", err)
	}
	if err := n.cursorHeldError(); err != nil {
		return nil, err // a deeplink would start Cursor
	}
	c := n.cursorCtl()
	_, running, err := c.Find()
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "cursor status unknown")
	}
	if !running {
		if _, err := c.Launch(ctx); err != nil {
			n.log.Warn("new chat: launch", "err", err.Error())
			return nil, protocol.NewError(protocol.CodeUnavailable, "could not start Cursor")
		}
		if n.br.waitGlass(ctx, bridgeOpenTimeout) {
			conv, ok, err := n.newChatViaBridge(ctx, a.Workspace, a.Prompt, a.Model, a.Effort, a.Fast, images)
			if err != nil {
				return nil, err
			}
			if ok {
				return created(conv)
			}
		} else if !named {
			n.pause(ctx, n.newChatDelay)
		}
	}
	if named {
		return nil, noDeeplink
	}
	n.beginBusy()
	err = c.OpenURL(ctx, link)
	n.endBusy()
	if err != nil {
		n.log.Warn("new chat: deeplink", "err", err.Error())
		return nil, protocol.NewError(protocol.CodeUnavailable, "could not hand the deeplink to Cursor")
	}
	n.log.Info("new chat requested", "workspace", name, "prompt_bytes", len(a.Prompt))
	return map[string]any{"opened": true, "needs_confirmation": true}, nil
}

const maxPrompt = 64 << 10

// newChatViaBridge creates the chat through the patch bridge (no dialog)
// and submits the prompt: in an agent window, else in the classic window
// that has the workspace open. false with no error means the bridge did not
// act (no such window, or the script answered a refusal other than
// "failed: ...", i.e. before it pressed New Agent) and the caller falls
// back to the deeplink. An error means the window acted, or may have (no
// answer in time), and no deeplink may follow. With a model every refusal
// is an error, and so with pictures.
func (n *Node) newChatViaBridge(ctx context.Context, workspace, prompt, model, effort string, fast *bool, images []bridgeImage) (string, bool, error) {
	if !n.br.Connected() {
		return "", false, nil
	}
	if workspace != "" && n.br.glass() == nil && n.br.forWorkspace(workspace) == nil {
		return "", false, nil
	}
	n.beginCreate()
	n.beginBusy()
	conv, err := n.br.newChat(ctx, workspace, prompt, model, effort, fast, images)
	n.endBusy()
	n.endCreate()
	if err == nil {
		return conv, true, nil
	}
	var eb *errBridge
	refused := errors.As(err, &eb)
	switch {
	case errors.Is(err, errAttachUnsupported):
		return "", false, attachRefused("Cursor")
	case errors.Is(err, errMoltenExit):
		return "", false, protocol.NewError(protocol.CodeUnavailable, "new chat: Molten is in use on this computer, so only Cursor's Agents window can start one; nothing was sent")
	case bridgeBusy(err):
		// the window is reloading: a deeplink now could be lost in it
		return "", false, protocol.NewError(protocol.CodeUnavailable, "new chat: the Cursor window is reloading; try again in a few seconds")
	case bridgeDraft(err), bridgeCreating(err):
		// a deeplink would land on the same draft, or the agent half made
		return "", false, bridgeError("new chat", err)
	case (model != "" || effort != "" || fast != nil) && refused && !strings.HasPrefix(eb.reason, "failed:"):
		return "", false, modelError("new chat", err)
	case len(images) > 0 && refused && !strings.HasPrefix(eb.reason, "failed:"):
		return "", false, bridgeError("new chat", err)
	case errors.Is(err, errNoBridge), refused && !strings.HasPrefix(eb.reason, "failed:"):
		n.log.Warn("new chat via bridge not possible; using the deeplink", "err", err.Error())
		return "", false, nil
	case refused:
		n.log.Warn("new chat opened in Cursor, prompt not sent", "err", err.Error())
		return "", false, protocol.NewError(protocol.CodeUnavailable, "new chat: opened in Cursor, but the prompt was not sent (%s)",
			strings.TrimSpace(strings.TrimPrefix(eb.reason, "failed:")))
	}
	n.log.Warn("new chat via bridge failed", "err", err.Error())
	return "", false, bridgeError("new chat", err)
}

// workspaceName is the name Cursor matches a prompt deeplink's workspace
// parameter against: the folder name, or a .code-workspace file's base name.
func workspaceName(path string) string {
	base := filepath.Base(filepath.Clean(path))
	return strings.TrimSuffix(base, ".code-workspace")
}

// isDir: a new agent takes a folder, never a file or a .code-workspace.
func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

func (n *Node) pause(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
