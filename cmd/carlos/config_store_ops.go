package main

import (
	"fmt"

	"github.com/georgebuilds/carlos/internal/config"
	"github.com/georgebuilds/carlos/internal/frame"
)

func switchActiveFrameInStore(store *config.Store, name string) (*config.Config, error) {
	return store.Update(func(c *config.Config) error {
		if c.Frames.Find(name) == nil {
			return fmt.Errorf("unknown frame: %s", name)
		}
		c.Frames.Active = name
		return nil
	})
}

func switchFrameModeInStore(store *config.Store, frameName, mode string) (*config.Config, error) {
	return store.Update(func(c *config.Config) error {
		f := c.Frames.Find(frameName)
		if f == nil {
			return fmt.Errorf("active frame %q vanished", frameName)
		}
		f.Mode = mode
		return nil
	})
}

func addFrameInStore(store *config.Store, f frame.Frame) (*config.Config, error) {
	return store.Update(func(c *config.Config) error {
		if c.Frames.Find(f.Name) != nil {
			return fmt.Errorf("frame %q already exists", f.Name)
		}
		c.Frames.List = append(c.Frames.List, f)
		return nil
	})
}

func persistModelChoiceInStore(store *config.Store, provider, model string) (*config.Config, error) {
	return store.Update(func(c *config.Config) error {
		persistModelChoice(c, activeFrameForDispatch(c, ""), provider, model)
		return nil
	})
}
