"use client";

import { useEffect, useRef, useState } from "react";

const DURATION_MS = 400;

function reducedMotion(): boolean {
  return typeof window !== "undefined" && window.matchMedia("(prefers-reduced-motion: reduce)").matches;
}

/**
 * Eases a displayed number toward `target` over ~400 ms. It snaps instead
 * when `mode` changes (a different kind of number), when either end is
 * null or not finite, and when the viewer prefers reduced motion.
 */
export function useTween(target: number | null, mode = ""): number | null {
  const [shown, setShown] = useState<number | null>(target);
  const current = useRef<number | null>(target);
  const lastMode = useRef(mode);

  useEffect(() => {
    const from = current.current;
    const snap =
      target === null ||
      from === null ||
      !Number.isFinite(target) ||
      !Number.isFinite(from) ||
      mode !== lastMode.current ||
      reducedMotion();
    lastMode.current = mode;
    if (snap || from === target) {
      current.current = target;
      setShown(target);
      return;
    }
    const start = performance.now();
    let raf = 0;
    const step = (now: number) => {
      const p = Math.min(1, (now - start) / DURATION_MS);
      const eased = 1 - Math.pow(1 - p, 3);
      const v = from + (target - from) * eased;
      current.current = v;
      setShown(v);
      if (p < 1) raf = requestAnimationFrame(step);
    };
    raf = requestAnimationFrame(step);
    return () => cancelAnimationFrame(raf);
  }, [target, mode]);

  return shown;
}
