package enterprise

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"
)

// acquireSyncGuard serializes legacy and multi-source directory writes as
// well as source configuration changes across all sharing the same store.
// It deliberately has no expiring lease and never steals an existing owner:
// Human CR and Matrix operations cannot be fenced transactionally, so an
// automatic timeout takeover could let a paused former owner mutate identity
// after the successor. Operators must ensure every old controller is stopped
// before removing a guard abandoned by a process crash.
func (s *Service) acquireSyncGuard(ctx context.Context, kind string) (string, error) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	state, err := s.store.Load(ctx)
	if err != nil {
		return "", err
	}
	if state.SyncOperation != nil {
		return "", errorf(http.StatusConflict, "目录更新正在进行或需要恢复（%s）", state.SyncOperation.StartedAt)
	}
	token := randomHexID(16)
	state.SyncOperation = &SyncOperationState{Owner: token, Kind: kind, StartedAt: time.Now().UTC().Format(time.RFC3339)}
	if err := s.saveState(ctx, state); err != nil {
		return "", err
	}
	return token, nil
}

func checkSyncOwner(state *State, token string) error {
	if state.SyncOperation == nil || token == "" || state.SyncOperation.Owner != token {
		return errorf(http.StatusConflict, "目录更新持有者发生变化，停止后续操作")
	}
	return nil
}

// completeSyncGuard waits only a bounded amount of time to release on normal
// completion/error, including a canceled HTTP request. Failed release is
// visible to the caller and leaves the guard in place (fail closed).
func (s *Service) completeSyncGuard(ctx context.Context, token string, outErr *error) {
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := s.releaseSyncGuard(releaseCtx, token); err != nil {
		// Prefer the explicit recovery message over an earlier error: a guard
		// failure means further mutations must stop, not be retried blindly.
		recovery := errorf(http.StatusServiceUnavailable, "目录更新锁释放失败，可能已发生部分变更；请先核对并恢复：%v", err)
		*outErr = errors.Join(recovery, *outErr)
	}
}

// Identity writes span multiple APIs. If a write has been attempted and the
// operation later fails, its result may be uncertain (for example a timeout
// after the API accepted the change). Preserve the guard for reconciliation
// instead of automatically admitting another directory writer.
func (s *Service) finishIdentitySync(ctx context.Context, token string, attempted *bool, outErr *error) {
	if *attempted && *outErr != nil {
		recovery := errorf(http.StatusServiceUnavailable, "目录更新可能已部分生效，锁已保留；请先核对并恢复")
		*outErr = errors.Join(recovery, *outErr)
		return
	}
	s.completeSyncGuard(ctx, token, outErr)
}

func (s *Service) releaseSyncGuard(ctx context.Context, token string) error {
	for i := 0; i < 10; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		s.stateMu.Lock()
		state, err := s.store.Load(ctx)
		if err == nil {
			err = checkSyncOwner(state, token)
			if err == nil {
				state.SyncOperation = nil
				err = s.saveState(ctx, state)
			} else {
				s.stateMu.Unlock()
				return err
			}
		}
		s.stateMu.Unlock()
		if err == nil {
			return nil
		}
		var conflict *Error
		if !errors.As(err, &conflict) || conflict.Status != http.StatusConflict {
			return err
		}
	}
	return errorf(http.StatusServiceUnavailable, "目录锁版本冲突，请人工恢复")
}

func checkStateCapacity(state *State) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return checkDocumentSize(int64(len(raw)))
}
