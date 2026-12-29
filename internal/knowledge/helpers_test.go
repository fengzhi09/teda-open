package knowledge

import "os"

// writeRaw 以原子替换方式写入目录原文，用于构造非法目录。
func writeRaw(path, raw string) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(raw), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
