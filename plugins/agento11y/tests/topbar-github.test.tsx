import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it } from 'vitest';
import { TopBar } from '../internal/local/web/src/shell';

afterEach(cleanup);

describe('TopBar header actions', () => {
  it('renders an external GitHub link outside nav and after the forwarding chip in DOM order', () => {
    const { container } = render(
      <TopBar tabs={[{ key: 'sessions', label: 'Sessions', href: '/' }]} activeTab="sessions" config={null} />,
    );

    const link = screen.getByRole('link', { name: 'Open grafana/agento11y on GitHub' });
    expect(link.getAttribute('href')).toBe('https://github.com/grafana/agento11y');
    expect(link.getAttribute('target')).toBe('_blank');
    const relTokens = (link.getAttribute('rel') ?? '').trim().split(/\s+/);
    expect(relTokens).toContain('noopener');
    expect(relTokens).toContain('noreferrer');
    expect(link.textContent?.trim()).toBe('GitHub');

    const nav = container.querySelector('nav');
    expect(nav?.contains(link)).toBe(false);

    const chipButton = screen.getByRole('button', { name: /Open the forwarding settings\./ });
    expect(chipButton.compareDocumentPosition(link) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
  });

  it('opens the forwarding chip tooltip with a viewport-capped width on focus', () => {
    render(<TopBar tabs={[{ key: 'sessions', label: 'Sessions', href: '/' }]} activeTab="sessions" config={null} />);

    const link = screen.getByRole('link', { name: 'Open grafana/agento11y on GitHub' });
    const chipButton = screen.getByRole('button', { name: /Open the forwarding settings\./ });

    fireEvent.focus(chipButton);
    const tooltip = screen.getByRole('note');
    expect(tooltip.id).toBe(chipButton.getAttribute('aria-describedby'));
    expect(tooltip.style.maxWidth).toBe('calc(100vw - 16px)');
    expect(link.parentElement?.contains(tooltip)).toBe(true);
  });
});
