package importer

import (
	"archive/zip"
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/map-services/company-data-api/internal"
	"github.com/map-services/company-data-api/internal/models"
)

// stripSICDescription keeps only the first 5 characters of a SIC code, removing the " - description" suffix.
func stripSICDescription(s string) string {
	if idx := strings.Index(s, " - "); idx > 0 {
		return s[:idx]
	}
	// Return first 5 chars if no separator
	if len(s) > 5 {
		return s[:5]
	}
	return s
}

type companyDataImporter struct {
	batchSize       int
	maxRecords      int
	recordsImported int
	db              *sql.DB

	// Reference data caches: value -> ID
	companyCategories  map[string]int
	companyStatuses    map[string]int
	accountsCategories map[string]int
	countries          map[string]int
	countryOrigins     map[string]int
	refCachesLoaded    bool
}

func NewCompanyDataImporter(db *sql.DB, maxRecords int) *companyDataImporter {
	return &companyDataImporter{
		batchSize:          5000,
		maxRecords:         maxRecords,
		db:                 db,
		companyCategories:  make(map[string]int),
		companyStatuses:    make(map[string]int),
		accountsCategories: make(map[string]int),
		countries:          make(map[string]int),
		countryOrigins:     make(map[string]int),
	}
}

// prepopulateRefCaches loads all existing reference table IDs into memory before import.
func (imp *companyDataImporter) prepopulateRefCaches() error {
	tables := []struct {
		cache  map[string]int
		table  string
		column string
	}{
		{imp.companyCategories, "company_categories", "code"},
		{imp.companyStatuses, "company_statuses", "code"},
		{imp.accountsCategories, "accounts_categories", "code"},
		{imp.countries, "countries", "name"},
		{imp.countryOrigins, "country_origins", "name"},
	}

	for _, t := range tables {
		rows, err := imp.db.Query(fmt.Sprintf("SELECT id, %s FROM %s", t.column, t.table))
		if err != nil {
			return fmt.Errorf("failed to query %s: %w", t.table, err)
		}
		for rows.Next() {
			var id int
			var value string
			if err := rows.Scan(&id, &value); err != nil {
				_ = rows.Close()
				return fmt.Errorf("failed to scan %s: %w", t.table, err)
			}
			t.cache[value] = id
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("failed to read %s: %w", t.table, err)
		}
		_ = rows.Close()
	}
	slog.Info("Pre-populated reference caches")
	return nil
}

func (imp *companyDataImporter) ensureRefCaches() error {
	if imp.refCachesLoaded {
		return nil
	}
	if err := imp.prepopulateRefCaches(); err != nil {
		return err
	}
	imp.refCachesLoaded = true
	return nil
}

// getOrCreateRefID looks up or inserts a reference value and returns its ID.
func (imp *companyDataImporter) getOrCreateRefID(tx *sql.Tx, cache map[string]int, table, column, value string) (any, error) {
	if value == "" {
		return nil, nil
	}
	if id, ok := cache[value]; ok {
		return id, nil
	}

	var id int
	err := tx.QueryRow(fmt.Sprintf("SELECT id FROM %s WHERE %s = ?", table, column), value).Scan(&id)
	if err == sql.ErrNoRows {
		result, err := tx.Exec(fmt.Sprintf("INSERT INTO %s (%s) VALUES (?)", table, column), value)
		if err != nil {
			return nil, fmt.Errorf("failed to insert into %s: %w", table, err)
		}
		lastID, err := result.LastInsertId()
		if err != nil {
			return nil, fmt.Errorf("failed to get last insert ID from %s: %w", table, err)
		}
		id = int(lastID)
	} else if err != nil {
		return nil, fmt.Errorf("failed to query %s: %w", table, err)
	}
	cache[value] = id
	return id, nil
}

// csvRow holds the raw CSV fields needed for import, avoiding the full CompanyData struct.
type csvRow struct {
	// Text fields (indices 0-12)
	companyName         string // 0
	companyNumber       string // 1
	regAddressCareOf    string // 2
	regAddressPOBox     string // 3
	regAddressLine1     string // 4
	regAddressLine2     string // 5
	regAddressPostTown  string // 6
	regAddressCounty    string // 7
	regAddressCountry   string // 8
	regAddressPostCode  string // 9
	companyCategory     string // 10
	companyStatus       string // 11
	countryOfOrigin     string // 12
	accountsAccCategory string // 19
	// Dates (indices 13-14, 17-18, 20-21, 53-54)
	dissolutionDate        *time.Time // 13
	incorporationDate      *time.Time // 14
	accountsNextDueDate    *time.Time // 17
	accountsLastMadeUpDate *time.Time // 18
	returnsNextDueDate     *time.Time // 20
	returnsLastMadeUpDate  *time.Time // 21
	confStmtNextDueDate    *time.Time // 53
	confStmtLastMadeUpDate *time.Time // 54
	// Int fields (indices 15-16)
	accountsRefDay   int // 15
	accountsRefMonth int // 16
	// Numeric string fields (indices 22-25, 30-31)
	mortgagesCharges       string // 22
	mortgagesOutstanding   string // 23
	mortgagesPartSatisfied string // 24
	mortgagesSatisfied     string // 25
	lpGenPartners          string // 30
	lpLimPartners          string // 31
	// SIC codes (indices 26-29, stripped)
	sicCode1 string // 26
	sicCode2 string // 27
	sicCode3 string // 28
	sicCode4 string // 29
}

func parseCSVRow(record []string) (*csvRow, error) {
	if len(record) < 55 {
		return nil, fmt.Errorf("record has fewer fields than expected: %d", len(record))
	}

	var err error
	parseDateField := func(index int, fieldName string) *time.Time {
		if err != nil {
			return nil
		}
		date, parseErr := parseDate(record[index])
		if parseErr != nil {
			err = fmt.Errorf("invalid %s: %w", fieldName, parseErr)
		}
		return date
	}

	parseIntField := func(index int, fieldName string) int {
		if err != nil {
			return 0
		}
		val, parseErr := parseInt(record[index])
		if parseErr != nil {
			err = fmt.Errorf("invalid %s: %w", fieldName, parseErr)
		}
		return val
	}

	row := &csvRow{
		companyName:            record[0],
		companyNumber:          record[1],
		regAddressCareOf:       record[2],
		regAddressPOBox:        record[3],
		regAddressLine1:        record[4],
		regAddressLine2:        record[5],
		regAddressPostTown:     record[6],
		regAddressCounty:       record[7],
		regAddressCountry:      record[8],
		regAddressPostCode:     record[9],
		companyCategory:        record[10],
		companyStatus:          record[11],
		countryOfOrigin:        record[12],
		accountsAccCategory:    record[19],
		dissolutionDate:        parseDateField(13, "DissolutionDate"),
		incorporationDate:      parseDateField(14, "IncorporationDate"),
		accountsRefDay:         parseIntField(15, "AccountsAccountRefDay"),
		accountsRefMonth:       parseIntField(16, "AccountsAccountRefMonth"),
		accountsNextDueDate:    parseDateField(17, "AccountsNextDueDate"),
		accountsLastMadeUpDate: parseDateField(18, "AccountsLastMadeUpDate"),
		returnsNextDueDate:     parseDateField(20, "ReturnsNextDueDate"),
		returnsLastMadeUpDate:  parseDateField(21, "ReturnsLastMadeUpDate"),
		mortgagesCharges:       record[22],
		mortgagesOutstanding:   record[23],
		mortgagesPartSatisfied: record[24],
		mortgagesSatisfied:     record[25],
		sicCode1:               stripSICDescription(record[26]),
		sicCode2:               stripSICDescription(record[27]),
		sicCode3:               stripSICDescription(record[28]),
		sicCode4:               stripSICDescription(record[29]),
		lpGenPartners:          record[30],
		lpLimPartners:          record[31],
		confStmtNextDueDate:    parseDateField(53, "ConfStmtNextDueDate"),
		confStmtLastMadeUpDate: parseDateField(54, "ConfStmtLastMadeUpDate"),
	}

	if err != nil {
		return nil, err
	}

	return row, nil
}

func fromCompanyDataCSV(record []string, headers []string) (*models.CompanyData, error) {
	row, err := parseCSVRow(record)
	if err != nil {
		return nil, err
	}

	company := &models.CompanyData{
		CompanyName:                       row.companyName,
		CompanyNumber:                     row.companyNumber,
		RegAddressCareOf:                  row.regAddressCareOf,
		RegAddressPOBox:                   row.regAddressPOBox,
		RegAddressAddressLine1:            row.regAddressLine1,
		RegAddressAddressLine2:            row.regAddressLine2,
		RegAddressPostTown:                row.regAddressPostTown,
		RegAddressCounty:                  row.regAddressCounty,
		RegAddressCountry:                 row.regAddressCountry,
		RegAddressPostCode:                row.regAddressPostCode,
		CompanyCategory:                   row.companyCategory,
		CompanyStatus:                     row.companyStatus,
		CountryOfOrigin:                   row.countryOfOrigin,
		DissolutionDate:                   row.dissolutionDate,
		IncorporationDate:                 row.incorporationDate,
		AccountsAccountRefDay:             row.accountsRefDay,
		AccountsAccountRefMonth:           row.accountsRefMonth,
		AccountsNextDueDate:               row.accountsNextDueDate,
		AccountsLastMadeUpDate:            row.accountsLastMadeUpDate,
		AccountsAccountCategory:           row.accountsAccCategory,
		ReturnsNextDueDate:                row.returnsNextDueDate,
		ReturnsLastMadeUpDate:             row.returnsLastMadeUpDate,
		MortgagesNumCharges:               row.mortgagesCharges,
		MortgagesNumOutstanding:           row.mortgagesOutstanding,
		MortgagesNumPartSatisfied:         row.mortgagesPartSatisfied,
		MortgagesNumSatisfied:             row.mortgagesSatisfied,
		SICCode1:                          row.sicCode1,
		SICCode2:                          row.sicCode2,
		SICCode3:                          row.sicCode3,
		SICCode4:                          row.sicCode4,
		LimitedPartnershipsNumGenPartners: row.lpGenPartners,
		LimitedPartnershipsNumLimPartners: row.lpLimPartners,
		ConfStmtNextDueDate:               row.confStmtNextDueDate,
		ConfStmtLastMadeUpDate:            row.confStmtLastMadeUpDate,
	}
	return company, nil
}

func companyDataToTuple(companyData models.CompanyData) []any {
	return []any{
		companyData.CompanyName,
		companyData.CompanyNumber,
		companyData.RegAddressCareOf,
		companyData.RegAddressPOBox,
		companyData.RegAddressAddressLine1,
		companyData.RegAddressAddressLine2,
		companyData.RegAddressPostTown,
		companyData.RegAddressCounty,
		companyData.RegAddressCountry,
		companyData.RegAddressPostCode,
		companyData.CompanyCategory,
		companyData.CompanyStatus,
		companyData.CountryOfOrigin,
		companyData.DissolutionDate,
		companyData.IncorporationDate,
		companyData.AccountsAccountRefDay,
		companyData.AccountsAccountRefMonth,
		companyData.AccountsNextDueDate,
		companyData.AccountsLastMadeUpDate,
		companyData.AccountsAccountCategory,
		companyData.ReturnsNextDueDate,
		companyData.ReturnsLastMadeUpDate,
		companyData.MortgagesNumCharges,
		companyData.MortgagesNumOutstanding,
		companyData.MortgagesNumPartSatisfied,
		companyData.MortgagesNumSatisfied,
		companyData.SICCode1,
		companyData.SICCode2,
		companyData.SICCode3,
		companyData.SICCode4,
		companyData.LimitedPartnershipsNumGenPartners,
		companyData.LimitedPartnershipsNumLimPartners,
		companyData.ConfStmtNextDueDate,
		companyData.ConfStmtLastMadeUpDate,
	}
}

func (importer *companyDataImporter) Import(zipPath string, _ http.Header) error {
	startedAt := logImportStart("company_data")
	initialRecordsImported := importer.recordsImported
	defer func() {
		logImportCompletion("company_data", startedAt, importer.recordsImported-initialRecordsImported)
	}()

	if importer.maxRecords < 0 {
		return fmt.Errorf("max records cannot be negative")
	}

	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("failed to open zip file: %w", err)
	}
	defer func() {
		if err := r.Close(); err != nil {
			slog.Error("error closing zip file", "error", err)
		}
	}()
	if err := importer.ensureRefCaches(); err != nil {
		return fmt.Errorf("failed to preload reference caches: %w", err)
	}

	indexDropped := false
	defer func() {
		if indexDropped {
			if _, err := importer.db.Exec(internal.CompanyDataPostcodeIndexSQL); err != nil {
				slog.Error("failed to restore company postcode index", "error", err)
			}
		}
	}()
	if _, err := importer.db.Exec(internal.DropCompanyDataPostcodeIndexSQL); err != nil {
		return fmt.Errorf("failed to drop company postcode index: %w", err)
	}
	indexDropped = true

	for _, f := range r.File {
		if importer.maxRecords > 0 && importer.recordsImported >= importer.maxRecords {
			break
		}
		if err := importer.processCSV(f); err != nil {
			return fmt.Errorf("failed to process CSV data: %w", err)
		}
	}

	slog.Info("Import completed successfully!")
	if _, err = importer.db.Exec(internal.CompanyDataPostcodeIndexSQL); err != nil {
		return fmt.Errorf("failed to restore company postcode index: %w", err)
	}
	indexDropped = false
	slog.Info("Analyzing \"company_data\" table")
	if _, err = importer.db.Exec("ANALYZE company_data"); err != nil {
		return fmt.Errorf("failed to analyze \"company_data\" table: %w", err)
	}
	return nil
}

func (importer *companyDataImporter) processCSV(f *zip.File) error {
	startTime := time.Now()
	if err := importer.ensureRefCaches(); err != nil {
		return fmt.Errorf("failed to preload reference caches: %w", err)
	}

	r, err := f.Open()
	if err != nil {
		return fmt.Errorf("failed to open embedded file %s in zip: %w", f.Name, err)
	}
	defer func() {
		if err := r.Close(); err != nil {
			slog.Error("error closing embedded zip file", "error", err)
		}
	}()

	remainingRecords := 0
	if importer.maxRecords > 0 {
		remainingRecords = importer.maxRecords - importer.recordsImported
		if remainingRecords <= 0 {
			return nil
		}
	}

	type companyDataBatch struct {
		records     []models.CompanyData
		lastLineNum int
		err         error
	}

	ctx, cancel := context.WithCancel(context.Background())
	batches := make(chan companyDataBatch, 3)
	producerDone := make(chan struct{})
	go func() {
		defer close(producerDone)
		defer close(batches)

		batch := make([]models.CompanyData, 0, importer.batchSize)
		parsedRecords := 0
		lineNum := 0
		sendBatch := func(records []models.CompanyData, lastLineNum int) bool {
			select {
			case batches <- companyDataBatch{records: records, lastLineNum: lastLineNum}:
				return true
			case <-ctx.Done():
				return false
			}
		}

		for result := range internal.ParseCSV(r, true, fromCompanyDataCSV) {
			if ctx.Err() != nil {
				return
			}
			lineNum = result.LineNum
			if result.Error != nil {
				select {
				case batches <- companyDataBatch{lastLineNum: lineNum, err: result.Error}:
				case <-ctx.Done():
				}
				return
			}

			batch = append(batch, *result.Value)
			parsedRecords++
			limitReached := remainingRecords > 0 && parsedRecords >= remainingRecords
			if len(batch) >= importer.batchSize || limitReached {
				if !sendBatch(batch, lineNum) {
					return
				}
				if limitReached {
					return
				}
				batch = make([]models.CompanyData, 0, importer.batchSize)
			}
		}

		if len(batch) > 0 {
			sendBatch(batch, lineNum)
		}
	}()
	defer func() {
		cancel()
		<-producerDone
	}()

	recordsProcessed := 0
	for batch := range batches {
		if batch.err != nil {
			return fmt.Errorf("error parsing line %d: %w", batch.lastLineNum, batch.err)
		}
		if err := importer.insertBatch(batch.records, batch.lastLineNum); err != nil {
			cancel()
			return fmt.Errorf("failed to insert company data batch at line %d: %w", batch.lastLineNum, err)
		}
		importer.recordsImported += len(batch.records)
		recordsProcessed += len(batch.records)
	}

	importer.logElapsed(startTime, recordsProcessed)
	return nil
}

func (importer *companyDataImporter) insertBatch(batch []models.CompanyData, lastLineNum int) (err error) {
	if len(batch) == 0 {
		return nil
	}

	tx, err := importer.db.Begin()
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() {
		if err != nil {
			if rbErr := tx.Rollback(); rbErr != nil {
				slog.Error("error rolling back transaction", "error", rbErr)
			}
		}
	}()

	stmt, err := tx.Prepare(internal.InsertCompanyDataSQL)
	if err != nil {
		return fmt.Errorf("failed to prepare statement: %w", err)
	}
	defer func() {
		if err := stmt.Close(); err != nil {
			slog.Error("failed to close statement", "error", err)
		}
	}()

	for _, cd := range batch {
		catID, err := importer.getOrCreateRefID(tx, importer.companyCategories, "company_categories", "code", cd.CompanyCategory)
		if err != nil {
			return err
		}
		statID, err := importer.getOrCreateRefID(tx, importer.companyStatuses, "company_statuses", "code", cd.CompanyStatus)
		if err != nil {
			return err
		}
		countryOriginID, err := importer.getOrCreateRefID(tx, importer.countryOrigins, "country_origins", "name", cd.CountryOfOrigin)
		if err != nil {
			return err
		}
		accCatID, err := importer.getOrCreateRefID(tx, importer.accountsCategories, "accounts_categories", "code", cd.AccountsAccountCategory)
		if err != nil {
			return err
		}
		countryID, err := importer.getOrCreateRefID(tx, importer.countries, "countries", "name", cd.RegAddressCountry)
		if err != nil {
			return err
		}

		mortgagesCharges := parseNullableInt(cd.MortgagesNumCharges)
		mortgagesOutstanding := parseNullableInt(cd.MortgagesNumOutstanding)
		mortgagesPartSatisfied := parseNullableInt(cd.MortgagesNumPartSatisfied)
		mortgagesSatisfied := parseNullableInt(cd.MortgagesNumSatisfied)
		lpGenPartners := parseNullableInt(cd.LimitedPartnershipsNumGenPartners)
		lpLimPartners := parseNullableInt(cd.LimitedPartnershipsNumLimPartners)

		tuple := []any{
			cd.CompanyName,
			cd.CompanyNumber,
			cd.RegAddressCareOf,
			cd.RegAddressPOBox,
			cd.RegAddressAddressLine1,
			cd.RegAddressAddressLine2,
			cd.RegAddressPostTown,
			cd.RegAddressCounty,
			countryID,
			cd.RegAddressPostCode,
			catID,
			statID,
			countryOriginID,
			cd.DissolutionDate,
			cd.IncorporationDate,
			cd.AccountsAccountRefDay,
			cd.AccountsAccountRefMonth,
			cd.AccountsNextDueDate,
			cd.AccountsLastMadeUpDate,
			accCatID,
			cd.ReturnsNextDueDate,
			cd.ReturnsLastMadeUpDate,
			mortgagesCharges,
			mortgagesOutstanding,
			mortgagesPartSatisfied,
			mortgagesSatisfied,
			cd.SICCode1,
			cd.SICCode2,
			cd.SICCode3,
			cd.SICCode4,
			lpGenPartners,
			lpLimPartners,
			cd.ConfStmtNextDueDate,
			cd.ConfStmtLastMadeUpDate,
		}

		_, err = stmt.Exec(tuple...)
		if err != nil {
			return fmt.Errorf("failed to execute row insert: %w", err)
		}
	}

	if err = tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}

	slog.Info("Inserted records", "lastLineNum", lastLineNum)
	return nil
}

// parseNullableInt converts a string to *int, returning nil for empty strings.
func parseNullableInt(s string) *int {
	if s == "" {
		return nil
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return nil
	}
	return &n
}

func (importer *companyDataImporter) logElapsed(startTime time.Time, totalRows int) {
	elapsed := time.Since(startTime)
	slog.Info("Import completed",
		"totalRows", totalRows,
		"elapsed", elapsed.String(),
		"rowsPerSecond", float64(totalRows)/elapsed.Seconds(),
	)
}
