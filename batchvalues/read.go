package batchvalues

import (
	"errors"
	"io"
)

const readFirstGrowth = 512

var ErrLongerThanLen = errors.New("batchvalues: reader returned more bytes than its Len")

type lengthReader interface {
	io.Reader
	Len() int
}

func ReadAllCharged(r io.Reader, charge, transient func(int64) error) ([]byte, error) {
	if lr, ok := r.(lengthReader); ok {
		return readExact(lr, charge)
	}
	return readGrowing(r, charge, transient)
}

func readExact(r lengthReader, charge func(int64) error) ([]byte, error) {
	n := r.Len()
	if err := chargeOrAccept(charge, int64(n)); err != nil {
		return nil, err
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	var probe [1]byte
	m, err := r.Read(probe[:])
	if m > 0 {
		return nil, ErrLongerThanLen
	}
	if err != nil && err != io.EOF {
		return nil, err
	}
	return buf, nil
}

func readGrowing(r io.Reader, charge, transient func(int64) error) ([]byte, error) {
	var buf []byte
	for {
		if len(buf) == cap(buf) {
			grown := max(readFirstGrowth, 2*cap(buf))
			if err := chargeOrAccept(transient, int64(cap(buf)+grown)); err != nil {
				return nil, err
			}
			next := make([]byte, len(buf), grown)
			copy(next, buf)
			buf = next
		}
		n, err := r.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	if err := chargeOrAccept(charge, int64(cap(buf))); err != nil {
		return nil, err
	}
	return buf, nil
}

func chargeOrAccept(charge func(int64) error, n int64) error {
	if charge == nil || n <= 0 {
		return nil
	}
	return charge(n)
}
