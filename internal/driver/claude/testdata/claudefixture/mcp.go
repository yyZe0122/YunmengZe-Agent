package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"slices"
)

func checkTaskRegistration(args []string, servers json.RawMessage) (bool, error) {
	index := slices.Index(args, "--mcp-config")
	if index < 0 && servers == nil {
		return false, nil
	}
	const config = `{"mcpServers":{"starscode":{"type":"sdk","name":"starscode","timeout":600000}}}`
	if index < 0 || index+1 == len(args) || args[index+1] != config || string(servers) != `["starscode"]` {
		return false, errors.New("fixture expected the same SDK MCP server in argv and initialize")
	}
	return true, nil
}

func sendMCP(outerID, method string, id, params any) error {
	message := map[string]any{"jsonrpc": "2.0", "method": method}
	if id != nil {
		message["id"] = id
	}
	if params != nil {
		message["params"] = params
	}
	return writeFrame(map[string]any{
		"type": "control_request", "request_id": outerID,
		"request": map[string]any{"subtype": "mcp_message", "server_name": "starscode", "message": message},
	})
}

func exchangeMCP(in *bufio.Reader, outerID, method string, id, params any) error {
	if err := sendMCP(outerID, method, id, params); err != nil {
		return err
	}
	frame, err := readInput(in)
	if err != nil {
		return err
	}
	if frame.Type != "control_response" || frame.Response.RequestID != outerID || frame.Response.Subtype != "success" {
		return errors.New("fixture expected an SDK MCP control response")
	}
	response := frame.Response.Response
	if method == "notifications/initialized" {
		if response == nil || len(response) != 0 {
			return errors.New("fixture expected an empty SDK MCP notification acknowledgment")
		}
	} else if len(response) != 1 || len(response["mcp_response"]) == 0 {
		return errors.New("fixture expected an inner MCP response")
	}
	return nil
}
