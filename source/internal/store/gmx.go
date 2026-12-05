package store

import "context"

type GMXOrder struct {
	Operation       string `json:"operation"`
	OrderKey        string `json:"orderKey"`
	Market          string `json:"market"`
	Kind            string `json:"kind"`
	CollateralWei   string `json:"collateralWei"`
	SizeUSD         string `json:"sizeUsd"`
	AcceptablePrice string `json:"acceptablePrice"`
	ExecutionFeeWei string `json:"executionFeeWei"`
	Status          string `json:"status"`
	Hash            string `json:"hash"`
	Calldata        string `json:"-"`
	Value           string `json:"-"`
	ErrorCode       string `json:"errorCode"`
	ErrorMessage    string `json:"errorMessage"`
	IsLong          bool   `json:"isLong"`
	ScanFromBlock   uint64 `json:"-"`
}

func (s *Store) BeginGMX(ctx context.Context, owner string, v GMXOrder) error {
	_, e := s.db.ExecContext(ctx, `INSERT INTO gmx_orders(operation,owner,order_key,market,kind,is_long,collateral_wei,size_usd,acceptable_price,execution_fee_wei,status,calldata,tx_value)VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`, v.Operation, owner, v.OrderKey, v.Market, v.Kind, v.IsLong, v.CollateralWei, v.SizeUSD, v.AcceptablePrice, v.ExecutionFeeWei, v.Status, v.Calldata, v.Value)
	return e
}
func (s *Store) UpdateGMX(ctx context.Context, op, old, status, hash, key string) (bool, error) {
	r, e := s.db.ExecContext(ctx, `UPDATE gmx_orders SET status=?,tx_hash=?,order_key=COALESCE(NULLIF(?, ''), order_key) WHERE operation=? AND status=?`, status, hash, key, op, old)
	if e != nil {
		return false, e
	}
	n, e := r.RowsAffected()
	return n != 0, e
}

// SetGMXError records the wallet's error code and message on an order.
func (s *Store) SetGMXError(ctx context.Context, op, code, message string) error {
	_, e := s.db.ExecContext(ctx, `UPDATE gmx_orders SET error_code=?,error_message=? WHERE operation=?`, code, message, op)
	return e
}

// RecordGMXKeeperScan commits the status and cursor together after a successful query.
func (s *Store) RecordGMXKeeperScan(ctx context.Context, order GMXOrder, status string, nextBlock uint64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE gmx_orders SET status=?,scan_from_block=?,error_code=?,error_message=? WHERE operation=? AND status=? AND scan_from_block=?`,
		status, nextBlock, order.ErrorCode, order.ErrorMessage, order.Operation, order.Status, order.ScanFromBlock)
	return err
}

func (s *Store) GMXHistory(ctx context.Context, owner string) ([]GMXOrder, error) {
	rows, e := s.db.QueryContext(ctx, `SELECT operation,order_key,market,kind,is_long,collateral_wei,size_usd,acceptable_price,execution_fee_wei,status,tx_hash,calldata,tx_value,error_code,error_message,scan_from_block FROM gmx_orders WHERE owner=? ORDER BY rowid DESC LIMIT 50`, owner)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []GMXOrder{}
	for rows.Next() {
		var v GMXOrder
		if e = rows.Scan(&v.Operation, &v.OrderKey, &v.Market, &v.Kind, &v.IsLong, &v.CollateralWei, &v.SizeUSD, &v.AcceptablePrice, &v.ExecutionFeeWei, &v.Status, &v.Hash, &v.Calldata, &v.Value, &v.ErrorCode, &v.ErrorMessage, &v.ScanFromBlock); e != nil {
			return nil, e
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
