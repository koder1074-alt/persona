package main

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/nwverse/persona/sdk/go/ext"
	"github.com/nwverse/persona/sdk/go/wire"
)

const (
	recordCollectionCaptures   = "captures"
	recordCollectionOperations = "operations"
	recordCollectionActive     = "active"
	recordCollectionPending    = "pending"
	recordCollectionFiled      = "filed"

	recordScanPage = 256
)

func recordContainsStatus(statuses []Status, status Status) bool {
	for _, candidate := range statuses {
		if candidate == status {
			return true
		}
	}
	return false
}

// recordHub is the subset of the public Hub used by the durable adapter. The
// narrow interface also keeps deterministic in-memory protocol tests small;
// production always passes the real *ext.Hub.
type recordHub interface {
	StorageRequest(context.Context) (wire.StorageRequestResult, error)
	RecordsGet(context.Context, wire.RecordsGetParams) (wire.RecordsGetResult, error)
	RecordsScan(context.Context, wire.RecordsScanParams) (wire.RecordsScanResult, error)
	RecordsCommit(context.Context, ext.RecordBatch) (wire.RecordsCommitResult, error)
}

type hubRecordStore struct {
	hub   recordHub
	scope Scope
}

var _ RecordStore = (*hubRecordStore)(nil)

func newHubRecordStore(hub recordHub, scope Scope) (*hubRecordStore, error) {
	if err := scope.validate(); err != nil {
		return nil, err
	}
	if hub == nil {
		return nil, ErrStoreUnavailable
	}
	return &hubRecordStore{hub: hub, scope: scope}, nil
}

type operationLink struct {
	CaptureID CaptureID `json:"capture_id"`
}

func (s *hubRecordStore) checkScope(scope Scope) error {
	if err := scope.validate(); err != nil {
		return err
	}
	if scope != s.scope {
		return errors.New("capture scope does not match the initialized trusted installation")
	}
	return nil
}

func (s *hubRecordStore) Insert(ctx context.Context, scope Scope, capture Capture) (Capture, bool, error) {
	if err := s.checkScope(scope); err != nil {
		return Capture{}, false, err
	}
	existing, found, err := s.GetByOperation(ctx, scope, capture.ClientOperationID)
	if err != nil {
		return Capture{}, false, err
	}
	if found {
		return existing, false, nil
	}

	createdSort := captureSortKey(capture.CreatedAt)
	encoded, err := json.Marshal(capture)
	if err != nil {
		return Capture{}, false, err
	}
	link, err := json.Marshal(operationLink{CaptureID: capture.ID})
	if err != nil {
		return Capture{}, false, err
	}
	ops := make([]wire.RecordOperation, 0, 4)
	put := func(collection string, key string, data []byte) error {
		op, err := ext.RecordPut(collection, key, 0, createdSort, data)
		if err == nil {
			ops = append(ops, op)
		}
		return err
	}
	if err := put(recordCollectionCaptures, string(capture.ID), encoded); err != nil {
		return Capture{}, false, err
	}
	if err := put(recordCollectionOperations, string(capture.ClientOperationID), link); err != nil {
		return Capture{}, false, err
	}
	if err := put(recordCollectionActive, string(capture.ID), encoded); err != nil {
		return Capture{}, false, err
	}
	if needsSorting(capture) {
		if err := put(recordCollectionPending, string(capture.ID), encoded); err != nil {
			return Capture{}, false, err
		}
	}
	if err := s.commit(ctx, nil, ops); err != nil {
		if isRecordConflict(err) {
			winner, found, readErr := s.GetByOperation(ctx, scope, capture.ClientOperationID)
			if readErr == nil && found {
				return winner, false, nil
			}
			if readErr != nil {
				return Capture{}, false, readErr
			}
		}
		return Capture{}, false, err
	}
	return capture, true, nil
}

func (s *hubRecordStore) GetByOperation(ctx context.Context, scope Scope, operation OperationID) (Capture, bool, error) {
	if err := s.checkScope(scope); err != nil {
		return Capture{}, false, err
	}
	linkRecord, found, err := s.get(ctx, recordCollectionOperations, string(operation))
	if err != nil || !found {
		return Capture{}, found, err
	}
	var link operationLink
	data, err := decodeRecordData(linkRecord)
	if err != nil {
		return Capture{}, false, err
	}
	if err := json.Unmarshal(data, &link); err != nil || link.CaptureID == "" {
		return Capture{}, false, fmt.Errorf("capture operation index is corrupt: %w", err)
	}
	captureRecord, found, err := s.get(ctx, recordCollectionCaptures, string(link.CaptureID))
	if err != nil {
		return Capture{}, false, err
	}
	if !found {
		return Capture{}, false, errors.New("capture operation points at a missing record")
	}
	capture, err := decodeCapture(captureRecord)
	return capture, err == nil, err
}

func (s *hubRecordStore) List(ctx context.Context, scope Scope, filter Filter) ([]Capture, error) {
	if err := s.checkScope(scope); err != nil {
		return nil, err
	}
	activeOnly := len(filter.Statuses) > 0
	for _, status := range filter.Statuses {
		if !activeStatus(status) {
			activeOnly = false
			break
		}
	}
	filedOnly := len(filter.Statuses) > 0
	for _, status := range filter.Statuses {
		if status != StatusFiled {
			filedOnly = false
			break
		}
	}

	var collection, order string
	var lower []byte
	stop := filter.Limit
	switch {
	case activeOnly:
		collection, order = recordCollectionActive, "sort_desc"
	case filedOnly && !filter.UpdatedSince.IsZero():
		// This index is ordered by update time to bound the changed window. The
		// public List contract still orders every returned row by creation time.
		collection, order = recordCollectionFiled, "sort_desc"
		lower = captureSortKey(filter.UpdatedSince)
		stop = 0
	default:
		collection, order = recordCollectionCaptures, "sort_desc"
	}
	rows, err := s.scan(ctx, collection, order, lower, func(capture Capture) bool {
		return (len(filter.Statuses) == 0 || recordContainsStatus(filter.Statuses, capture.Status)) &&
			(filter.UpdatedSince.IsZero() || !capture.UpdatedAt.Before(filter.UpdatedSince))
	}, stop)
	if err != nil {
		return nil, err
	}
	if collection == recordCollectionFiled && stop == 0 && filter.Limit > 0 {
		sortCapturesCreated(rows)
		if len(rows) > filter.Limit {
			rows = rows[:filter.Limit]
		}
	}
	return rows, nil
}

func (s *hubRecordStore) Pending(ctx context.Context, scope Scope, limit int) ([]Capture, error) {
	return s.work(ctx, scope, recordCollectionPending, limit, needsSorting)
}

// PendingFilings reads the active index: it also has the captures that were sorted before filing was allowed.
func (s *hubRecordStore) PendingFilings(ctx context.Context, scope Scope, limit int) ([]Capture, error) {
	return s.work(ctx, scope, recordCollectionActive, limit, needsFiling)
}

func (s *hubRecordStore) PendingNotices(ctx context.Context, scope Scope, limit int) ([]Capture, error) {
	return s.work(ctx, scope, recordCollectionPending, limit, needsNotice)
}

// The pending collection is the index of captures with work left: sorting, or a notice to send. Both kinds share it, so
// notices need no further record permission.
func needsSorting(c Capture) bool { return c.Status == StatusNew && c.Attempts < maxSortAttempts }
func needsNotice(c Capture) bool  { return c.Notice != nil }
func needsFiling(c Capture) bool  { return c.Status == StatusSorted && c.FileAttempts < maxFileAttempts }

func (s *hubRecordStore) work(ctx context.Context, scope Scope, collection string, limit int, match func(Capture) bool) ([]Capture, error) {
	if err := s.checkScope(scope); err != nil {
		return nil, err
	}
	return s.scan(ctx, collection, "sort_asc", nil, match, limit)
}

func (s *hubRecordStore) SaveClassification(ctx context.Context, scope Scope, id CaptureID, result Classification, notify bool, at time.Time) (bool, error) {
	return s.update(ctx, scope, id, func(capture *Capture) bool {
		if capture.Status != StatusNew && capture.Status != StatusSorted {
			return false
		}
		if notify && capture.Status == StatusNew {
			capture.Notice = &Notice{}
		}
		capture.Classification, capture.Status, capture.UpdatedAt = result, StatusSorted, at
		return true
	})
}

func (s *hubRecordStore) FailClassification(ctx context.Context, scope Scope, id CaptureID, at time.Time) error {
	_, err := s.update(ctx, scope, id, func(capture *Capture) bool {
		if capture.Status != StatusNew {
			return false
		}
		capture.Attempts++
		capture.UpdatedAt = at
		if capture.Attempts >= maxSortAttempts {
			capture.Status = StatusFailed
		}
		return true
	})
	return err
}

func (s *hubRecordStore) SettleFiling(ctx context.Context, scope Scope, id CaptureID, to *FiledTo, at time.Time) error {
	_, err := s.update(ctx, scope, id, func(capture *Capture) bool {
		if capture.Status != StatusSorted {
			return false
		}
		if to == nil {
			capture.FileAttempts++
			return true
		}
		capture.Status, capture.FiledTo, capture.UpdatedAt = StatusFiled, to, at
		return true
	})
	return err
}

// SettleNotice leaves UpdatedAt alone: sending a notice does not change the capture for the owner.
func (s *hubRecordStore) SettleNotice(ctx context.Context, scope Scope, id CaptureID, accepted bool) error {
	_, err := s.update(ctx, scope, id, func(capture *Capture) bool {
		if capture.Notice == nil {
			return false
		}
		attempts := capture.Notice.Attempts + 1
		capture.Notice = &Notice{Attempts: attempts}
		if accepted || attempts >= maxNoticeAttempts {
			capture.Notice = nil
		}
		return true
	})
	return err
}

// update applies change to one capture and its indexes in one commit, rereading after a conflict. changed=false means
// change declined the row as it is now.
func (s *hubRecordStore) update(ctx context.Context, scope Scope, id CaptureID, change func(*Capture) bool) (bool, error) {
	if err := s.checkScope(scope); err != nil {
		return false, err
	}
	var conflict error
	for range 3 {
		changed, err := s.updateOnce(ctx, id, change)
		if !isRecordConflict(err) {
			return changed, err
		}
		conflict = err
	}
	return false, fmt.Errorf("capture kept conflicting with concurrent updates: %w", conflict)
}

func (s *hubRecordStore) updateOnce(ctx context.Context, id CaptureID, change func(*Capture) bool) (bool, error) {
	main, found, err := s.get(ctx, recordCollectionCaptures, string(id))
	if err != nil {
		return false, err
	}
	if !found {
		return false, ErrCaptureNotFound
	}
	capture, err := decodeCapture(main)
	if err != nil {
		return false, err
	}
	if !change(&capture) {
		return false, nil
	}
	encoded, err := json.Marshal(capture)
	if err != nil {
		return false, err
	}
	createdSort := captureSortKey(capture.CreatedAt)
	ops := []wire.RecordOperation{mustRecordPut(recordCollectionCaptures, id, main, createdSort, encoded)}
	for _, index := range []struct {
		collection string
		keep       bool
		sortKey    []byte
	}{
		{recordCollectionActive, activeStatus(capture.Status), createdSort},
		{recordCollectionPending, needsSorting(capture) || needsNotice(capture), createdSort},
		{recordCollectionFiled, capture.Status == StatusFiled, captureSortKey(capture.UpdatedAt)},
	} {
		current, found, err := s.get(ctx, index.collection, string(id))
		if err != nil {
			return false, err
		}
		switch {
		case index.keep: // a missing index row is repaired: its expected revision is then zero
			ops = append(ops, mustRecordPut(index.collection, id, current, index.sortKey, encoded))
		case found:
			ops = append(ops, ext.RecordRemove(index.collection, string(id), recordRevision(current)))
		}
	}
	if err := s.commit(ctx, nil, ops); err != nil {
		return false, err
	}
	return true, nil
}

func (s *hubRecordStore) get(ctx context.Context, collection, key string) (wire.StorageRecord, bool, error) {
	result, err := s.hub.RecordsGet(ctx, wire.RecordsGetParams{Collection: collection, Keys: []string{key}})
	if err != nil {
		return wire.StorageRecord{}, false, err
	}
	if len(result.Results) != 1 {
		return wire.StorageRecord{}, false, errors.New("capture record read returned an incomplete result")
	}
	lookup := result.Results[0]
	if !lookup.Found || lookup.Record == nil {
		return wire.StorageRecord{}, false, nil
	}
	return *lookup.Record, true, nil
}

func (s *hubRecordStore) scan(
	ctx context.Context,
	collection, order string,
	lower []byte,
	match func(Capture) bool,
	stop int,
) ([]Capture, error) {
	params := wire.RecordsScanParams{Collection: collection, Order: order, Limit: recordScanPage}
	if lower != nil {
		params.LowerB64 = base64.StdEncoding.EncodeToString(lower)
	}
	var rows []Capture
	for {
		page, err := s.hub.RecordsScan(ctx, params)
		if err != nil {
			return nil, err
		}
		for _, record := range page.Records {
			capture, err := decodeCapture(record)
			if err != nil {
				return nil, err
			}
			if !match(capture) {
				continue
			}
			rows = append(rows, capture)
			if stop > 0 && len(rows) >= stop {
				return rows, nil
			}
		}
		if !page.HasMore {
			return rows, nil
		}
		if page.NextCursor == "" {
			return nil, errors.New("capture record scan has more rows without a cursor")
		}
		params.Cursor = page.NextCursor
	}
}

func (s *hubRecordStore) commit(ctx context.Context, guards []wire.RecordGuard, ops []wire.RecordOperation) error {
	request, err := s.hub.StorageRequest(ctx)
	if err != nil {
		return err
	}
	result, err := s.hub.RecordsCommit(ctx, ext.RecordBatch{RequestID: request.RequestID, Guards: guards, Ops: ops})
	if err != nil {
		return err
	}
	if result.State != "committed" {
		return errors.New("capture record batch did not commit completely")
	}
	return nil
}

func mustRecordPut(collection string, id CaptureID, current wire.StorageRecord, sortKey, data []byte) wire.RecordOperation {
	expected := int64(0)
	if current.Key != "" {
		expected = recordRevision(current)
	}
	op, err := ext.RecordPut(collection, string(id), expected, sortKey, data)
	if err != nil {
		panic(err) // The fixed collection/key and bounded JSON were validated before this helper.
	}
	return op
}

func recordRevision(record wire.StorageRecord) int64 {
	value, err := strconv.ParseInt(record.Revision, 10, 64)
	if err != nil || value <= 0 {
		panic("capture record has an invalid revision")
	}
	return value
}

func decodeRecordData(record wire.StorageRecord) ([]byte, error) {
	data, err := base64.StdEncoding.Strict().DecodeString(record.DataB64)
	if err != nil {
		return nil, fmt.Errorf("capture record is not canonical base64: %w", err)
	}
	return data, nil
}

func decodeCapture(record wire.StorageRecord) (Capture, error) {
	data, err := decodeRecordData(record)
	if err != nil {
		return Capture{}, err
	}
	var capture Capture
	if err := json.Unmarshal(data, &capture); err != nil || capture.ID == "" {
		return Capture{}, fmt.Errorf("capture record is corrupt: %w", err)
	}
	return capture, nil
}

func captureSortKey(at time.Time) []byte {
	utc := at.UTC()
	key := make([]byte, 12)
	// Flip the sign bit so signed Unix seconds preserve chronological byte
	// order, including dates before 1970. Nanoseconds avoid second-scale ties.
	binary.BigEndian.PutUint64(key[:8], uint64(utc.Unix())^(1<<63))
	binary.BigEndian.PutUint32(key[8:], uint32(utc.Nanosecond()))
	return key
}

func sortCapturesCreated(rows []Capture) {
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].CreatedAt.Equal(rows[j].CreatedAt) {
			return rows[i].ID > rows[j].ID
		}
		return rows[i].CreatedAt.After(rows[j].CreatedAt)
	})
}

func activeStatus(status Status) bool {
	return status == StatusNew || status == StatusSorted || status == StatusFailed
}

func isRecordConflict(err error) bool {
	var rpcErr *ext.Error
	return errors.As(err, &rpcErr) && rpcErr.Code == "storage_conflict"
}
