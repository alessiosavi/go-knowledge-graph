package conversation

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"
	"unsafe"
)

const (
	DefaultRetention  = 30 * 24 * time.Hour
	deletionRetention = 30 * 24 * time.Hour
	defaultMaxRecords = 4096
	defaultMaxBytes   = 64 << 20
)

type Operation string

const (
	OpReserveUser Operation = "reserve_user"
	OpCreate      Operation = "create"
	OpAppend      Operation = "append"
	OpCheckWrite  Operation = "check_write"
	OpHead        Operation = "head"
	OpGet         Operation = "get"
	OpReplay      Operation = "replay"
	OpTouch       Operation = "touch"
	OpCheckpoint  Operation = "checkpoint"
	OpDelete      Operation = "delete"
	OpDeleteUser  Operation = "delete_user"
	OpExpire      Operation = "expire"
)

type MemoryOptions struct {
	Now                  func() time.Time
	Retention            time.Duration
	MaxRecords, MaxBytes int
	// CreateWindow covers the longest first turn that can still commit,
	// measured from request entry. Defaults to 65 seconds.
	CreateWindow time.Duration
	// Before runs outside the store lock. Tests can block on ctx, inject
	// read/write failures, or commit a deletion before an in-flight write.
	Before func(context.Context, Operation) error
}

// Memory is a bounded, process-local store. Restart loses all state.
type Memory struct {
	mu            sync.Mutex
	opts          MemoryOptions
	records       map[string]ResponseRecord
	conversations map[string]*memoryConversation
	tombstones    map[string]tombstone
	users         map[userBinding]*userState
	shortFences   shortFences
	bytes         int
}

type memoryConversation struct {
	Conversation
	ids      []string
	revision uint64
}

type tombstone struct {
	access    Access
	deletedAt time.Time
}

type userBinding struct {
	principal Principal
	user      string
}

type userState struct {
	refs      int // live conversations and in-flight first turns
	deletedAt time.Time
}

func NewMemory(opts MemoryOptions) *Memory {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Retention <= 0 {
		opts.Retention = DefaultRetention
	}
	if opts.MaxRecords <= 0 {
		opts.MaxRecords = defaultMaxRecords
	}
	if opts.MaxBytes <= 0 {
		opts.MaxBytes = defaultMaxBytes
	}
	if opts.CreateWindow <= 0 {
		opts.CreateWindow = 65 * time.Second
	}
	return &Memory{
		opts:          opts,
		records:       make(map[string]ResponseRecord),
		conversations: make(map[string]*memoryConversation),
		tombstones:    make(map[string]tombstone),
		users:         make(map[userBinding]*userState),
		shortFences:   newShortFences(opts.MaxRecords, opts.CreateWindow),
	}
}

// lock starts the operation or returns its context/fault error without
// acquiring the lock. Check the context again after acquiring it.
func (m *Memory) lock(ctx context.Context, op Operation) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.opts.Before != nil {
		if err := m.opts.Before(ctx, op); err != nil {
			return err
		}
	}
	m.mu.Lock()
	if err := ctx.Err(); err != nil {
		m.mu.Unlock()
		return err
	}
	return nil
}

func (m *Memory) ReserveUser(ctx context.Context, principal Principal, user string) (func(), error) {
	if user == "" {
		return nil, ErrConflict
	}
	if err := m.lock(ctx, OpReserveUser); err != nil {
		return nil, err
	}
	defer m.mu.Unlock()
	key := userBinding{principal, user}
	if err := m.pinUser(key, m.opts.Now()); err != nil {
		return nil, err
	}
	return sync.OnceFunc(func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.unpinUser(key)
	}), nil
}

func (m *Memory) pinUser(key userBinding, now time.Time) error {
	state := m.users[key]
	if state == nil {
		if len(m.users) >= 2*m.opts.MaxRecords {
			m.purgeDeletionMarkers(now)
			if len(m.users) >= 2*m.opts.MaxRecords {
				return ErrCapacity
			}
		}
		state = &userState{}
		m.users[key] = state
	}
	state.refs++
	return nil
}

func (m *Memory) unpinUser(key userBinding) {
	state := m.users[key]
	state.refs--
	if state.refs == 0 && state.deletedAt.IsZero() {
		delete(m.users, key)
	}
}

func (m *Memory) Create(ctx context.Context, conv Conversation, first ResponseRecord) error {
	if err := m.lock(ctx, OpCreate); err != nil {
		return err
	}
	defer m.mu.Unlock()
	if first.ID == "" || conv.ID == "" || conv.Access.Domain == "" ||
		first.ConversationID != conv.ID || first.PreviousID != "" ||
		first.Access != conv.Access || first.User != conv.User || m.conversations[conv.ID] != nil {
		return ErrConflict
	}
	now := m.opts.Now()
	if err := m.checkFence(first, now); err != nil {
		return err
	}
	conv.CreatedAt, conv.LastUsedAt, conv.DeletedAt = now, now, time.Time{}
	row := &memoryConversation{Conversation: conv}
	key := userBinding{conv.Access.Principal, conv.User}
	if conv.User != "" {
		if err := m.pinUser(key, now); err != nil {
			return err
		}
	}
	if err := m.insert(row, first, now); err != nil {
		if conv.User != "" {
			m.unpinUser(key)
		}
		return err
	}
	m.conversations[conv.ID] = row
	return nil
}

func (m *Memory) Append(ctx context.Context, rec ResponseRecord) error {
	if err := m.lock(ctx, OpAppend); err != nil {
		return err
	}
	defer m.mu.Unlock()
	now := m.opts.Now()
	conv, err := m.appendTarget(rec, now)
	if err != nil {
		return err
	}
	if err := m.checkFence(rec, now); err != nil {
		return err
	}
	return m.insert(conv, rec, now)
}

func (m *Memory) CheckWrite(ctx context.Context, rec ResponseRecord) error {
	if err := m.lock(ctx, OpCheckWrite); err != nil {
		return err
	}
	defer m.mu.Unlock()
	now := m.opts.Now()
	if err := m.checkFence(rec, now); err != nil {
		return err
	}
	if rec.PreviousID != "" {
		conv, err := m.appendTarget(rec, now)
		if err != nil {
			return err
		}
		conv.LastUsedAt = now
	}
	return nil
}

func (m *Memory) appendTarget(rec ResponseRecord, now time.Time) (*memoryConversation, error) {
	conv := m.conversations[rec.ConversationID]
	if !m.live(conv, now) {
		return nil, ErrConversationDeleted
	}
	parent, found := m.records[rec.PreviousID]
	if !found || parent.ConversationID != conv.ID || rec.Access != conv.Access || rec.User != conv.User {
		return nil, ErrNotFound
	}
	return conv, nil
}

func (m *Memory) checkFence(rec ResponseRecord, now time.Time) error {
	if rec.User == "" {
		return nil
	}
	key := userBinding{rec.Access.Principal, rec.User}
	state := m.users[key]
	if state != nil && !state.deletedAt.IsZero() &&
		now.Sub(state.deletedAt) < deletionRetention && !rec.StartedAt.After(state.deletedAt) {
		return ErrConversationDeleted
	}
	if rec.PreviousID == "" {
		if m.shortFences.blocks(key, rec.StartedAt, now) {
			return ErrConversationDeleted
		}
		// A delayed context timer must not allow a first turn to commit
		// after a forget that could have fenced it has expired.
		if !rec.StartedAt.IsZero() && now.Sub(rec.StartedAt) >= m.opts.CreateWindow {
			return context.DeadlineExceeded
		}
	}
	return nil
}

func (m *Memory) insert(conv *memoryConversation, rec ResponseRecord, now time.Time) error {
	if _, found := m.records[rec.ID]; found || !m.tombstones[rec.ID].deletedAt.IsZero() || rec.ID == "" {
		return ErrConflict
	}
	rec.Bytes = recordBytes(rec)
	if len(m.records) >= m.opts.MaxRecords || rec.Bytes > m.opts.MaxBytes-m.bytes {
		return ErrCapacity
	}
	// Each stored response reserves room for its own deletion marker,
	// even when all live slots and the extra marker headroom are occupied.
	if len(m.records)+len(m.tombstones) >= 2*m.opts.MaxRecords {
		m.purgeDeletionMarkers(now)
		if len(m.records)+len(m.tombstones) >= 2*m.opts.MaxRecords {
			return ErrCapacity
		}
	}
	m.records[rec.ID] = cloneRecord(rec)
	m.bytes += rec.Bytes
	conv.ids = append(conv.ids, rec.ID)
	conv.LastUsedAt = now
	conv.revision++
	return nil
}

func (m *Memory) live(conv *memoryConversation, now time.Time) bool {
	return conv != nil && conv.LastUsedAt.After(now.Add(-m.opts.Retention))
}

func matches(access, stored Access) bool {
	return access.Principal == stored.Principal && (access.Domain == "" || access.Domain == stored.Domain)
}

func (m *Memory) lookup(access Access, id string) (ResponseRecord, *memoryConversation, error) {
	rec, found := m.records[id]
	if !found || !matches(access, rec.Access) {
		return ResponseRecord{}, nil, ErrNotFound
	}
	conv := m.conversations[rec.ConversationID]
	if !m.live(conv, m.opts.Now()) {
		return ResponseRecord{}, nil, ErrNotFound
	}
	return rec, conv, nil
}

func (c *memoryConversation) head() Head {
	return Head{ConversationID: c.ID, Domain: c.Access.Domain, User: c.User, Revision: c.revision}
}

func (m *Memory) Head(ctx context.Context, access Access, id string) (Head, error) {
	if err := m.lock(ctx, OpHead); err != nil {
		return Head{}, err
	}
	defer m.mu.Unlock()
	_, conv, err := m.lookup(access, id)
	if err != nil {
		return Head{}, err
	}
	return conv.head(), nil
}

func (m *Memory) Get(ctx context.Context, access Access, id string) (ResponseRecord, error) {
	if err := m.lock(ctx, OpGet); err != nil {
		return ResponseRecord{}, err
	}
	defer m.mu.Unlock()
	rec, _, err := m.lookup(access, id)
	return cloneRecord(rec), err
}

func (m *Memory) Replay(ctx context.Context, access Access, id string) (Replay, error) {
	if err := m.lock(ctx, OpReplay); err != nil {
		return Replay{}, err
	}
	defer m.mu.Unlock()
	rec, conv, err := m.lookup(access, id)
	if err != nil {
		return Replay{}, err
	}
	replay := Replay{Head: conv.head()}
	scope := make(map[string]struct{})
	for rec.ID != "" {
		for _, domain := range rec.AuthorizationScope {
			scope[domain] = struct{}{}
		}
		if replay.Checkpoint == nil {
			replay.Turns = append(replay.Turns, cloneTurn(rec.Turn))
			replay.Checkpoint = cloneCheckpoint(rec.Checkpoint)
		}
		rec = m.records[rec.PreviousID]
	}
	slices.Reverse(replay.Turns)
	replay.AuthorizationScope = slices.Sorted(maps.Keys(scope))
	return replay, nil
}

func (m *Memory) Touch(ctx context.Context, access Access, id string) error {
	if err := m.lock(ctx, OpTouch); err != nil {
		return err
	}
	defer m.mu.Unlock()
	_, conv, err := m.lookup(access, id)
	if err == nil {
		conv.LastUsedAt = m.opts.Now()
	}
	return err
}

func (m *Memory) SaveCheckpoint(ctx context.Context, conversationID, id string, checkpoint Checkpoint) error {
	if err := m.lock(ctx, OpCheckpoint); err != nil {
		return err
	}
	defer m.mu.Unlock()
	rec := m.records[id]
	conv := m.conversations[conversationID]
	if rec.ConversationID != conversationID || !m.live(conv, m.opts.Now()) {
		return ErrNotFound
	}
	prior := rec.Bytes
	rec.Checkpoint = &checkpoint
	rec.Bytes = recordBytes(rec)
	if rec.Bytes-prior > m.opts.MaxBytes-m.bytes {
		return ErrCapacity
	}
	rec.Checkpoint = cloneCheckpoint(rec.Checkpoint)
	m.records[id] = rec
	m.bytes += rec.Bytes - prior
	conv.revision++
	return nil
}

func (m *Memory) Delete(ctx context.Context, access Access, id string) error {
	if err := m.lock(ctx, OpDelete); err != nil {
		return err
	}
	defer m.mu.Unlock()
	now := m.opts.Now()
	if stone, ok := m.tombstones[id]; ok && now.Sub(stone.deletedAt) < deletionRetention && matches(access, stone.access) {
		return nil
	}
	_, conv, err := m.lookup(access, id)
	if err != nil {
		return err
	}
	m.remove(conv, now)
	return nil
}

func (m *Memory) DeleteUser(ctx context.Context, principal Principal, user string) error {
	if err := m.lock(ctx, OpDeleteUser); err != nil {
		return err
	}
	defer m.mu.Unlock()
	if user == "" {
		return ErrConflict
	}
	now := m.opts.Now()
	key := userBinding{principal, user}
	state := m.users[key]
	if state == nil || state.refs == 0 {
		m.shortFences.add(key, now)
		return nil
	}
	state.deletedAt = now
	for _, conv := range m.conversations {
		if conv.Access.Principal == principal && conv.User == user {
			m.remove(conv, now)
		}
	}
	return nil
}

func (m *Memory) remove(conv *memoryConversation, deletedAt time.Time) {
	for _, id := range conv.ids {
		m.bytes -= m.records[id].Bytes
		delete(m.records, id)
		if !deletedAt.IsZero() {
			m.tombstones[id] = tombstone{access: conv.Access, deletedAt: deletedAt}
		}
	}
	delete(m.conversations, conv.ID)
	if conv.User != "" {
		m.unpinUser(userBinding{conv.Access.Principal, conv.User})
	}
}

func (m *Memory) Expire(ctx context.Context, idleBefore time.Time) (int, error) {
	if err := m.lock(ctx, OpExpire); err != nil {
		return 0, err
	}
	defer m.mu.Unlock()
	now := m.opts.Now()
	m.purgeDeletionMarkers(now)
	m.shortFences.expire(now)
	count := 0
	for _, conv := range m.conversations {
		if !conv.LastUsedAt.After(idleBefore) {
			m.remove(conv, time.Time{})
			count++
		}
	}
	return count, nil
}

func (m *Memory) purgeDeletionMarkers(now time.Time) {
	for id, stone := range m.tombstones {
		if now.Sub(stone.deletedAt) >= deletionRetention {
			delete(m.tombstones, id)
		}
	}
	for key, state := range m.users {
		if !state.deletedAt.IsZero() && now.Sub(state.deletedAt) >= deletionRetention {
			state.deletedAt = time.Time{}
			if state.refs == 0 {
				delete(m.users, key)
			}
		}
	}
}

func cloneRecord(rec ResponseRecord) ResponseRecord {
	rec.Rendered = slices.Clone(rec.Rendered)
	rec.AuthorizationScope = slices.Clone(rec.AuthorizationScope)
	rec.Turn = cloneTurn(rec.Turn)
	rec.Checkpoint = cloneCheckpoint(rec.Checkpoint)
	return rec
}

func cloneTurn(turn Turn) Turn {
	turn.History = slices.Clone(turn.History)
	turn.ContextProductIDs = slices.Clone(turn.ContextProductIDs)
	turn.Evidence = cloneEvidence(turn.Evidence)
	turn.Cards = slices.Clone(turn.Cards)
	return turn
}

func cloneEvidence(e Evidence) Evidence {
	e.Products = slices.Clone(e.Products)
	for i := range e.Products {
		e.Products[i].Aliases = slices.Clone(e.Products[i].Aliases)
	}
	e.Passages = slices.Clone(e.Passages)
	e.CitedProducts = slices.Clone(e.CitedProducts)
	e.CitedPassages = slices.Clone(e.CitedPassages)
	return e
}

func cloneCheckpoint(cp *Checkpoint) *Checkpoint {
	if cp == nil {
		return nil
	}
	copy := *cp
	copy.Evidence = cloneEvidence(cp.Evidence)
	copy.Cards = slices.Clone(cp.Cards)
	return &copy
}

func recordBytes(rec ResponseRecord) int {
	return int(unsafe.Sizeof(rec)) + len(rec.ID) + len(rec.ConversationID) + len(rec.PreviousID) +
		len(rec.Access.Principal.Name) + len(rec.Access.Principal.Source) + len(rec.Access.Domain) + len(rec.User) +
		len(rec.Model) + len(rec.InstructionsMode) + len(rec.InstructionsSHA256) + len(rec.Instructions) +
		len(rec.Rendered) + stringsBytes(rec.AuthorizationScope) + turnBytes(rec.Turn) + checkpointBytes(rec.Checkpoint)
}

// Size accounting includes decoded slice elements and the bytes their strings
// retain. The independent entry limit bounds map/list and allocator overhead.
func stringsBytes(values []string) int {
	n := cap(values) * int(unsafe.Sizeof(""))
	for _, value := range values {
		n += len(value)
	}
	return n
}

func turnBytes(turn Turn) int {
	n := len(turn.Input) + len(turn.Output) + cap(turn.History)*int(unsafe.Sizeof(HistoryTurn{}))
	for _, message := range turn.History {
		n += len(message.Role) + len(message.Text)
	}
	return n + stringsBytes(turn.ContextProductIDs) + evidenceBytes(turn.Evidence) + stringsBytes(turn.Cards)
}

func evidenceBytes(e Evidence) int {
	n := cap(e.Products)*int(unsafe.Sizeof(ProductRef{})) + cap(e.Passages)*int(unsafe.Sizeof(PassageRef{}))
	for _, p := range e.Products {
		n += len(p.ID) + stringsBytes(p.Aliases)
	}
	for _, p := range e.Passages {
		n += len(p.ID) + len(p.DocumentID)
	}
	return n + stringsBytes(e.CitedProducts) + stringsBytes(e.CitedPassages)
}

func checkpointBytes(cp *Checkpoint) int {
	if cp == nil {
		return 0
	}
	return int(unsafe.Sizeof(*cp)) + len(cp.Summary) + evidenceBytes(cp.Evidence) + stringsBytes(cp.Cards)
}
