package store

import (
	"os"
	"path/filepath"
)

// Usage 汇总本地内容寻址存储的占用：字节数与对象数。
// 镜像策略视图的 storage.used_bytes 与预览的预算判断都取自这里。
// 目录不存在（全新节点）记为 0，不算错误。
func (s *Store) Usage() (bytes int64, blobs int, err error) {
	root := filepath.Join(s.dataDir, "blobs", "sha256")
	err = filepath.WalkDir(root, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			if os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return infoErr
		}
		bytes += info.Size()
		blobs++
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		return 0, 0, err
	}
	return bytes, blobs, nil
}
