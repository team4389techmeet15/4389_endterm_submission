package app

import "context"

// GetChainHead reads the latest verified header of the active RPC for the block and gas chips.
// It never waits for the chain gate: a chip refresh that finds it taken gets chain_busy and keeps its last value.
func (a *API) GetChainHead(ctx context.Context, _ GetChainHeadRequest) (GetChainHeadResponse, error) {
	if err := a.requireStore(); err != nil {
		return GetChainHeadResponse{}, err
	}
	reader, ok := a.chainReader.(HeadReader)
	if !ok {
		return GetChainHeadResponse{}, NewError("chain_reader_unavailable", "chain reader is not available in this build phase")
	}
	rpcConn, done, err := a.activeRPCEndpoint(ctx, false)
	if err != nil {
		return GetChainHeadResponse{}, err
	}
	defer done()
	rpcCtx, cancel := context.WithTimeout(ctx, rpcRequestTimeout)
	defer cancel()
	// With Helios on, the header comes through its loopback URL on purpose: ReadHead hashes it locally either way.
	head, err := reader.ReadHead(rpcCtx, rpcConn.ep, rpcConn.profile.ChainID)
	if err != nil {
		return GetChainHeadResponse{}, mapChainAPIError(err)
	}
	return GetChainHeadResponse{
		ChainID:       uint64(head.ChainID),
		BlockNumber:   head.BlockNumber,
		BlockTimeUnix: head.BlockTimeUnix,
		BaseFeeWei:    head.BaseFeeWei,
	}, nil
}
