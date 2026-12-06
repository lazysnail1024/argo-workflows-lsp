package lsp

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/lazysnail1024/argo-workflows-lsp/internal/analysis"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/workspace"
)

func read(r *bufio.Reader) (message, error) {
	length, size := -1, 0
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return message{}, err
		}
		size += len(line)
		if size > 8192 {
			return message{}, errors.New("header exceeds limit")
		}
		if line == "\r\n" {
			break
		}
		k, v, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			return message{}, errors.New("invalid header")
		}
		if strings.EqualFold(k, "Content-Length") {
			if length != -1 {
				return message{}, errors.New("duplicate Content-Length")
			}
			parsed, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil {
				return message{}, err
			}
			length = parsed
		}
	}
	if length < 0 || length > 10*1024*1024 {
		return message{}, errors.New("invalid Content-Length")
	}
	data := make([]byte, length)
	if _, err := io.ReadFull(r, data); err != nil {
		return message{}, err
	}
	var m message
	if err := json.Unmarshal(data, &m); err != nil {
		return message{}, err
	}
	if m.JSONRPC != "2.0" {
		return message{}, errors.New("invalid JSON-RPC request")
	}
	if m.Method != "" {
		if len(m.Result) != 0 || len(m.Error) != 0 {
			return message{}, errors.New("invalid JSON-RPC request")
		}
		return m, nil
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(data, &fields)
	_, has := fields["method"]
	var id string
	validResp := !has && len(m.Params) == 0 && json.Unmarshal(m.ID, &id) == nil &&
		(strings.HasPrefix(id, "argo-workflows-render:") || strings.HasPrefix(id, referenceCandidateRequestPrefix)) &&
		(len(m.Result) == 0) != (len(m.Error) == 0)
	if !validResp {
		return message{}, errors.New("invalid JSON-RPC response")
	}
	if len(m.Error) > 0 {
		f, ok := unmarshal[struct {
			Code    *int
			Message *string
		}](m.Error)
		if !ok || f.Code == nil || f.Message == nil {
			return message{}, errors.New("invalid JSON-RPC response error")
		}
	}
	return m, nil
}

func (s *session) write(value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if len(data) > 10*1024*1024 {
		return errors.New("output exceeds limit")
	}
	_, err = fmt.Fprintf(s.out, "Content-Length: %d\r\n\r\n%s", len(data), data)
	return err
}

func (s *session) notify(method string, params any) error {
	return s.write(rpcNotification{JSONRPC: "2.0", Method: method, Params: params})
}

func (s *session) showMsg(typ int, msg string) error {
	return s.notify("window/showMessage", showMessageParams{Type: typ, Message: msg})
}

func (s *session) finishCommand(id json.RawMessage, result any, msg, showID, showURI string, sel any) error {
	if err := s.reply(id, result); err != nil {
		return err
	}
	if err := s.showMsg(3, msg); err != nil {
		return err
	}
	if !s.showDocument || showURI == "" {
		return nil
	}
	return s.write(rpcRequest{
		JSONRPC: "2.0",
		ID:      showID,
		Method:  "window/showDocument",
		Params:  showDocumentParams{URI: showURI, External: false, TakeFocus: true, Selection: sel},
	})
}

func (s *session) reply(id json.RawMessage, result any) error {
	if actions, ok := result.([]lspCodeAction); s.method == "textDocument/codeAction" && ok {
		if s.candidateActionAllowed && s.explainPosition != nil {
			if doc, header, err := s.referenceCandidateInput(s.focus); err == nil {
				res, err := s.collectReferenceCandidates(doc, header, s.explainPosition)
				if err != nil {
					return s.referenceCandidateFailure(id, err)
				}
				if res != nil {
					b, root, cfgHash := s.buffers[s.focus], s.root(s.focus), shaHex(catalogIdentity(header, s.override))
					epoch, _ := s.rootEpochs(s.focus)
					for i, item := range res.explanation.Items {
						actions = append(actions, cmdAction(
							"Argo Workflows: open candidate "+candDesc(root, item)+" (binding unproven)",
							referenceCandidateActionKind,
							referenceCandidateCommand,
							referenceCandidateArgument{
								explanationArgument: explanationArgument{s.focus, b.version, s.epoch, epoch, s.explainPosition},
								Revision:            b.snapshot.Revision(),
								Root:                root,
								Scope:               doc.Target.ID,
								ConfigurationHash:   cfgHash,
								Target:              res.targets[i],
							},
						))
					}
				}
			}
		}
		if b, opened := s.buffers[s.focus]; s.explainActionAllowed && opened && s.root(s.focus) != "" {
			if name, _ := filePath(s.focus); filepath.Base(name) != ".argo-workflows-ls.yaml" {
				epoch, _ := s.rootEpochs(s.focus)
				actions = append(actions, cmdAction(
					"Argo Workflows: explain current analysis",
					"source.explainAnalysis",
					explainCommand,
					explanationArgument{s.focus, b.version, s.epoch, epoch, s.explainPosition},
				))
			}
		}
		result = actions
	}
	return s.write(rpcResponse{JSONRPC: "2.0", ID: id, Result: result})
}

func (s *session) replyEdit(id json.RawMessage, w workspace.Workspace, result any) error {
	s.editConfiguration = &editConfiguration{w.Root, s.override, catalogIdentity(w, s.override)}
	return s.reply(id, result)
}

func operationRefusal(op string, err error) analysis.OperationAvailability {
	var r *analysis.Refusal
	if !errors.As(err, &r) {
		r = analysis.Refuse("SAFETY_UNPROVEN", err.Error())
	}
	return analysis.OperationAvailability{Operation: op, Refusal: r}
}

func (s *session) failureError(id json.RawMessage, code int, op string, err error) error {
	if len(id) == 0 {
		return nil
	}
	return s.write(rpcErrorResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error: rpcErrorBody{
			Code:    code,
			Message: err.Error(),
			Data:    operationRefusal(op, err),
		},
	})
}

func (s *session) failure(id json.RawMessage, code int, text string) error {
	if code == -32801 || code == -32800 {
		reason := "CANCELLED"
		if code == -32801 {
			reason = "STALE_INPUT"
		}
		return s.failureError(id, code, s.method, analysis.Refuse(reason, text))
	}
	if len(id) == 0 {
		return nil
	}
	return s.write(rpcErrorResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error:   rpcErrorBody{Code: code, Message: text},
	})
}

func (s *session) writeRPCError(id json.RawMessage, method string, err error) error {
	var re rpcErr
	if errors.As(err, &re) {
		if re.ref {
			return s.failureError(id, re.code, cmp.Or(re.op, method), re.err)
		}
		return s.failure(id, re.code, re.err.Error())
	}
	return err
}
