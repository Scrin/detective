import '@testing-library/jest-dom/vitest'
import { cleanup } from '@testing-library/react'
import { afterEach } from 'vitest'

// Without Vitest's globals, Testing Library can't register its own cleanup: each test gets a fresh document.
afterEach(cleanup)

// jsdom lays nothing out, so it has no scrolling: the evidence chips scroll their item into view.
Element.prototype.scrollIntoView = () => {}

// jsdom has no canvas: the LED wall draws nothing in tests, and says what it shows in text.
HTMLCanvasElement.prototype.getContext = (() => null) as typeof HTMLCanvasElement.prototype.getContext
