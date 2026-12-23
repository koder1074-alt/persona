//persona:layer library
package agentwait

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/textfmt"
)

// NormalizeSend accepts message as a fallback for text and checks the requested effort.
func NormalizeSend(a *assistantwire.AgentSendInput, rawMessage json.RawMessage, hasScope bool) error {
	var err error
	if a.Effort, err = ValidateEffortValue(a.Effort); err != nil {
		return err
	}
	if a.Effort != "" && hasScope {
		return errors.New("effort cannot be combined with communication_scope")
	}
	if strings.TrimSpace(a.Text) == "" && len(rawMessage) != 0 {
		var message string
		if err := json.Unmarshal(rawMessage, &message); err != nil {
			return fmt.Errorf("arguments: message: %w", err)
		}
		a.Text = message
	}
	return nil
}

// ApprovalInput binds the proposal to the resolved address, including when the caller used an alias or prefix.
func ApprovalInput(args json.RawMessage, machine, session string) (json.RawMessage, error) {
	var proposal map[string]json.RawMessage
	if err := json.Unmarshal(args, &proposal); err != nil {
		return nil, err
	}
	proposal["machine"], _ = json.Marshal(machine)
	proposal["session_id"], _ = json.Marshal(session)
	return json.Marshal(proposal)
}

// SendSummary identifies the chat and the words that the owner is being asked to send.
func SendSummary(a assistantwire.AgentSendInput, row proto.Session, machine, resumeNote string) string {
	if resumeNote != "" {
		return resumeNote + "\n\n" + a.Text
	}
	label := textfmt.AgentLabel(row) + " · " + machine
	if a.Effort != "" {
		label += fmt.Sprintf(" [effort: %s]", a.Effort)
	}
	return label + "\n\n" + a.Text
}
