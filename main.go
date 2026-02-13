package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"sort"
	"time"

	"golang.org/x/oauth2/google"
	"google.golang.org/api/option"
	"google.golang.org/api/sheets/v4"
)

// Main structs to map the JSON response
type LoginResponse struct {
	AccessToken string `json:"access_token"`
}

type StatusResponse struct {
	Status string `json:"status"`
	Body   struct {
		Clusters map[string]interface{} `json:"clusters"`
		Message  string                 `json:"message,omitempty"`
	} `json:"body"`
}

func main() {
	// 1. Load environment variables
	apiRoute := os.Getenv("API_ROUTE")
	adminToken := os.Getenv("ADMIN_TOKEN")
	spreadsheetID := os.Getenv("SPREADSHEET_ID")
	credsFile := os.Getenv("GOOGLE_APPLICATION_CREDENTIALS")

	if apiRoute == "" || adminToken == "" || spreadsheetID == "" || credsFile == "" {
		log.Fatal("Environment variables API_ROUTE, ADMIN_TOKEN, SPREADSHEET_ID, and GOOGLE_APPLICATION_CREDENTIALS must be set")
	}

	// 2. Authenticate with the restricted endpoint
	log.Println("Authenticating with API...")
	token, err := getAccessToken(apiRoute, adminToken)
	if err != nil {
		log.Fatalf("Failed to get access token: %v", err)
	}

	// 3. Query the endpoint and poll for completion
	log.Println("Initiating status request...")
	clusterData, hasErrors, err := pollForStatus(apiRoute, token)
	if err != nil {
		log.Fatalf("Failed to retrieve cluster status: %v", err)
	}

	if hasErrors {
		log.Printf("Warning: Some clusters reported errors, but proceeding with available data...")
	}

	// 4. Dynamically flatten and prepare data for Google Sheets
	log.Println("Flattening data and generating dynamic header...")

	headerMap := make(map[string]bool)
	var flattenedClusters []map[string]string
	var errorRows []int // Track which row indices have errors for formatting

	// Track cluster status
	for clusterName, clusterInterface := range clusterData.Body.Clusters {
		flattenedData := flatten(clusterInterface, "")

		// Add the cluster name as a field
		flattenedData["cluster_name"] = clusterName

		// Check if this cluster has an error
		clusterMap, ok := clusterInterface.(map[string]interface{})
		if ok {
			if errorMsg, hasError := clusterMap["message"].(string); hasError && errorMsg != "" {
				flattenedData["cluster_status"] = "ERROR"
				flattenedData["error_message"] = errorMsg
			} else {
				flattenedData["cluster_status"] = "OK"
				flattenedData["error_message"] = ""
			}
		} else {
			flattenedData["cluster_status"] = "UNKNOWN"
			flattenedData["error_message"] = ""
		}

		for key := range flattenedData {
			headerMap[key] = true
		}
		flattenedClusters = append(flattenedClusters, flattenedData)
	}

	var header []string
	for key := range headerMap {
		header = append(header, key)
	}
	sort.Strings(header)

	// Ensure cluster_status and error_message are at the beginning for visibility
	header = moveToFront(header, "cluster_name")
	header = moveToFront(header, "cluster_status")
	header = moveToFront(header, "error_message")

	headerRow := make([]interface{}, len(header))
	for i, v := range header {
		headerRow[i] = v
	}

	rows := [][]interface{}{headerRow}

	for _, clusterData := range flattenedClusters {
		var row []interface{}
		hasError := false
		for _, key := range header {
			value, ok := clusterData[key]
			if !ok {
				row = append(row, "")
			} else {
				row = append(row, value)
				// Track if this row has an error
				if key == "cluster_status" && value == "ERROR" {
					hasError = true
				}
			}
		}
		rows = append(rows, row)
		if hasError {
			errorRows = append(errorRows, len(rows)-1) // Row index (1-based, including header)
		}
	}

	// 5. Update the Google Sheet
	log.Println("Updating Google Sheet...")
	ctx := context.Background()

	// Set up Google Sheets client
	b, err := os.ReadFile(credsFile)
	if err != nil {
		log.Fatalf("Unable to read client secret file: %v", err)
	}
	config, err := google.JWTConfigFromJSON(b, sheets.SpreadsheetsScope)
	if err != nil {
		log.Fatalf("Unable to parse client secret file to config: %v", err)
	}
	client := config.Client(ctx)
	srv, err := sheets.NewService(ctx, option.WithHTTPClient(client))
	if err != nil {
		log.Fatalf("Unable to retrieve Sheets client: %v", err)
	}

	// Write data to sheet
	valueRange := &sheets.ValueRange{
		Values: rows,
	}

	_, err = srv.Spreadsheets.Values.Clear(spreadsheetID, "full_data!A1:Z", &sheets.ClearValuesRequest{}).Do()
	if err != nil {
		log.Fatalf("Failed to clear sheet: %v", err)
	}

	_, err = srv.Spreadsheets.Values.Update(spreadsheetID, "full_data!A1", valueRange).ValueInputOption("USER_ENTERED").Do()
	if err != nil {
		log.Fatalf("Failed to update sheet: %v", err)
	}

	// Apply conditional formatting to highlight error rows
	if len(errorRows) > 0 {
		log.Printf("Applying conditional formatting to %d error row(s)...", len(errorRows))
		err = applyErrorFormatting(ctx, srv, spreadsheetID, errorRows, len(header))
		if err != nil {
			log.Printf("Warning: Failed to apply conditional formatting: %v", err)
		}
	}

	if hasErrors {
		log.Printf("Sheet updated with partial data. %d cluster(s) had errors.", len(errorRows))
	} else {
		log.Println("Successfully updated Google Sheet!")
	}
}

// moveToFront moves a string to the front of a slice if it exists
func moveToFront(slice []string, item string) []string {
	for i, v := range slice {
		if v == item {
			// Remove from current position
			slice = append(slice[:i], slice[i+1:]...)
			// Add to front
			return append([]string{item}, slice...)
		}
	}
	return slice
}

// applyErrorFormatting applies red background color to error rows
func applyErrorFormatting(ctx context.Context, srv *sheets.Service, spreadsheetID string, errorRows []int, numColumns int) error {
	// Get the sheet ID for "full_data"
	spreadsheet, err := srv.Spreadsheets.Get(spreadsheetID).Do()
	if err != nil {
		return fmt.Errorf("failed to get spreadsheet: %v", err)
	}

	var sheetID int64 = -1
	for _, sheet := range spreadsheet.Sheets {
		if sheet.Properties.Title == "full_data" {
			sheetID = sheet.Properties.SheetId
			break
		}
	}

	if sheetID == -1 {
		return fmt.Errorf("sheet 'full_data' not found")
	}

	// Create cell update requests for each error row
	var requests []*sheets.Request

	for _, rowIndex := range errorRows {
		// Convert to 0-based index
		rowIdx := int64(rowIndex - 1)

		// Create cells with formatting for the entire row
		var cells []*sheets.CellData
		for col := int64(0); col < int64(numColumns); col++ {
			cells = append(cells, &sheets.CellData{
				UserEnteredFormat: &sheets.CellFormat{
					BackgroundColor: &sheets.Color{
						Red:   1.0,
						Green: 0.9,
						Blue:  0.9,
					},
					TextFormat: &sheets.TextFormat{
						ForegroundColor: &sheets.Color{
							Red:   0.8,
							Green: 0.0,
							Blue:  0.0,
						},
						Bold: true,
					},
				},
			})
		}

		requests = append(requests, &sheets.Request{
			UpdateCells: &sheets.UpdateCellsRequest{
				Range: &sheets.GridRange{
					SheetId:          sheetID,
					StartRowIndex:     rowIdx,
					EndRowIndex:       rowIdx + 1,
					StartColumnIndex:  0,
					EndColumnIndex:    int64(numColumns),
				},
				Rows: []*sheets.RowData{
					{Values: cells},
				},
				Fields: "userEnteredFormat(backgroundColor,textFormat)",
			},
		})
	}

	// Apply all formatting in a batch
	if len(requests) > 0 {
		batchUpdate := &sheets.BatchUpdateSpreadsheetRequest{
			Requests: requests,
		}

		_, err = srv.Spreadsheets.BatchUpdate(spreadsheetID, batchUpdate).Do()
		if err != nil {
			return fmt.Errorf("failed to apply formatting: %v", err)
		}
	}

	return nil
}

// flatten recursively flattens a nested map and collects all key-value pairs.
func flatten(jsonMap interface{}, prefix string) map[string]string {
	flattened := make(map[string]string)

	switch m := jsonMap.(type) {
	case map[string]interface{}:
		for key, value := range m {
			// Skip the message field as we handle it separately
			if key == "message" {
				continue
			}
			newPrefix := key
			if prefix != "" {
				newPrefix = prefix + "_" + key
			}
			switch nestedValue := value.(type) {
			case map[string]interface{}:
				nestedFlattened := flatten(nestedValue, newPrefix)
				for k, v := range nestedFlattened {
					flattened[k] = v
				}
			case []interface{}:
				if len(nestedValue) > 0 {
					nestedFlattened := flatten(nestedValue[0], newPrefix)
					for k, v := range nestedFlattened {
						flattened[k] = v
					}
				}
			case string:
				flattened[newPrefix] = nestedValue
			case float64:
				flattened[newPrefix] = fmt.Sprintf("%v", nestedValue)
			case bool:
				flattened[newPrefix] = fmt.Sprintf("%t", nestedValue)
			default:
				flattened[newPrefix] = fmt.Sprintf("%v", nestedValue)
			}
		}
	}
	return flattened
}

func getAccessToken(apiRoute, adminToken string) (string, error) {
	req, err := http.NewRequest("GET", apiRoute+"/api/v1/login", nil)
	if err != nil {
		return "", err
	}
	req.Header.Add("Authorization", "Bearer "+adminToken)

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("login failed with status: %s", resp.Status)
	}

	var loginResp LoginResponse
	if err := json.NewDecoder(resp.Body).Decode(&loginResp); err != nil {
		return "", err
	}
	return loginResp.AccessToken, nil
}

func pollForStatus(apiRoute, token string) (*StatusResponse, bool, error) {
	// First, initiate the status request with a POST
	initialReq, err := http.NewRequest("POST", apiRoute+"/api/v1/ocp-shared-clusters/status", nil)
	if err != nil {
		return nil, false, err
	}
	initialReq.Header.Add("Authorization", "Bearer "+token)

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(initialReq)
	if err != nil {
		return nil, false, err
	}
	resp.Body.Close()

	// Then, poll the status with GET
	var lastResponse *StatusResponse
	hasErrors := false

	for i := 0; i < 10; i++ {
		log.Printf("Polling for status (attempt %d/10)...", i+1)
		time.Sleep(2 * time.Second) // Wait between polls

		statusReq, err := http.NewRequest("GET", apiRoute+"/api/v1/ocp-shared-clusters/status", nil)
		if err != nil {
			return nil, false, err
		}
		statusReq.Header.Add("Authorization", "Bearer "+token)

		statusResp, err := client.Do(statusReq)
		if err != nil {
			return nil, false, err
		}
		defer statusResp.Body.Close()

		var data StatusResponse
		if err := json.NewDecoder(statusResp.Body).Decode(&data); err != nil {
			return nil, false, err
		}

		lastResponse = &data

		// Accept "success" status immediately
		if data.Status == "success" {
			return &data, false, nil
		}

		// Accept "error" status if we have cluster data available
		if data.Status == "error" {
			if len(data.Body.Clusters) > 0 {
				log.Printf("Status is 'error' but %d cluster(s) available, accepting partial data", len(data.Body.Clusters))
				hasErrors = true
				return &data, hasErrors, nil
			}
			// If error but no clusters, continue polling
			log.Printf("Status is 'error' with no cluster data, continuing to poll...")
		}

		// For "running" or "initializing", continue polling
	}

	// If we have a last response with cluster data, return it even if status wasn't success
	if lastResponse != nil && len(lastResponse.Body.Clusters) > 0 {
		log.Printf("Polling completed with status '%s', but %d cluster(s) available, proceeding with partial data",
			lastResponse.Status, len(lastResponse.Body.Clusters))
		if lastResponse.Status == "error" {
			hasErrors = true
		}
		return lastResponse, hasErrors, nil
	}

	return nil, false, fmt.Errorf("polling timed out, status never reached 'success' and no cluster data available")
}
