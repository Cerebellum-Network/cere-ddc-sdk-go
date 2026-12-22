# Change Log

## Unreleased

### Changed
1. `storage`: `ResolveName` returns `ErrRecordRejected` for a record whose signer is not trusted for the bucket. Configure signers with `WithBucketOwners` or `WithTrustedRecordSigners`; `WithoutRecordVerification` keeps the previous behaviour.
2. `storage`: `PutPiece`, `PutNode` and `GetNode` return `ErrCIDMismatch` when content and CID do not match.
3. `indexer`: an `http://` base URL needs `WithInsecureHTTP`.
4. `core`: `Verify` returns false for a key or signature of the wrong length.
5. `contract`: an event that cannot be decoded is logged and not passed to its handler.

### Removed
1. The `dac` module (`CollectionPoint`, `SignFulfillment`).

## v0.1.5

### Features
1. The log format has been restructured in order to align with modifications in the data activity collection format.
2. The functionality to send acknowledgements has been implemented.
3. Subscription to smart contract events has been incorporated to facilitate cache purging.
4. A new event `BucketAvailabilityUpdated` has been introduced into the contract.

### Bug Fixes
1. The bug, that ignore replication factor from smart contract if it set as string