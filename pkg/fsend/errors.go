package fsend

import "github.com/polius/fsend/internal/fserrors"

// Sentinel errors returned, possibly wrapped, by Send, SendText and Receive.
// Match them with errors.Is. Context cancellation returns context.Canceled or
// context.DeadlineExceeded instead.
var (
	ErrServerUnreachable      = fserrors.ErrServerUnreachable
	ErrCodeNotFound           = fserrors.ErrCodeNotFound
	ErrCodeAlreadyClaimed     = fserrors.ErrCodeAlreadyClaimed
	ErrSessionConflict        = fserrors.ErrSessionConflict
	ErrInvalidCodeFormat      = fserrors.ErrInvalidCodeFormat
	ErrReceiverDeclined       = fserrors.ErrReceiverDeclined
	ErrSessionExpired         = fserrors.ErrSessionExpired
	ErrDiskFull               = fserrors.ErrDiskFull
	ErrWriteFailed            = fserrors.ErrWriteFailed
	ErrReadFailed             = fserrors.ErrReadFailed
	ErrHashMismatch           = fserrors.ErrHashMismatch
	ErrPathTraversal          = fserrors.ErrPathTraversal
	ErrTargetExists           = fserrors.ErrTargetExists
	ErrConnectFailed          = fserrors.ErrConnectFailed
	ErrProtocolError          = fserrors.ErrProtocolError
	ErrRateLimited            = fserrors.ErrRateLimited
	ErrServerRetired          = fserrors.ErrServerRetired
	ErrPartialMismatch        = fserrors.ErrPartialMismatch
	ErrTransientFailure       = fserrors.ErrTransientFailure
	ErrWrongPassword          = fserrors.ErrWrongPassword
	ErrPeerAuthFailed         = fserrors.ErrPeerAuthFailed
	ErrRelayCapHit            = fserrors.ErrRelayCapHit
	ErrRelayBudgetExhausted   = fserrors.ErrRelayBudgetExhausted
	ErrUsage                  = fserrors.ErrUsage
	ErrSourceNotFound         = fserrors.ErrSourceNotFound
	ErrLANListenerFailed      = fserrors.ErrLANListenerFailed
	ErrServerAuthRequired     = fserrors.ErrServerAuthRequired
	ErrRelayIdleTimeout       = fserrors.ErrRelayIdleTimeout
	ErrPasswordRequired       = fserrors.ErrPasswordRequired
	ErrPeerCancelled          = fserrors.ErrPeerCancelled
	ErrIncompatibleVersion    = fserrors.ErrIncompatibleVersion
	ErrUnsendableSymlink      = fserrors.ErrUnsendableSymlink
	ErrTooManyPairingFailures = fserrors.ErrTooManyPairingFailures
	ErrServerCertUntrusted    = fserrors.ErrServerCertUntrusted
	ErrTooManyEntries         = fserrors.ErrTooManyEntries
	ErrClientTooOld           = fserrors.ErrClientTooOld
	ErrServerTooOld           = fserrors.ErrServerTooOld
	ErrUDPBlocked             = fserrors.ErrUDPBlocked
)
